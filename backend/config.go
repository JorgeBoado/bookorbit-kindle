package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type ReaderPrefs struct {
	Footer     string  `json:"footer"`
	Ragged     bool    `json:"ragged"`
	NoHyphens  bool    `json:"noHyphens"`
	Night      bool    `json:"night"`
	FontFamily string  `json:"fontFamily"` // "serif", "sans", "publisher"
	FontSize   int     `json:"fontSize"`   // px, e.g. 22
	LineHeight float64 `json:"lineHeight"` // e.g. 1.6
	MarginX    int     `json:"marginX"`    // px
	MarginY    int     `json:"marginY"`    // px
	PdfCrop    bool    `json:"pdfCrop"`    // auto-crop white margins
	PdfDpi     int     `json:"pdfDpi"`     // render DPI (default 170)
	PdfZoom    int     `json:"pdfZoom"`    // 100 = fit page, 130 = zoom
	ViewMode   string  `json:"viewMode"`   // "grid" or "list"
}

type Config struct {
	AuthEpoch       uint64      `json:"authEpoch,omitempty"`
	ProgressUserID  int         `json:"progressUserId,omitempty"`
	ProgressBinding string      `json:"progressBinding,omitempty"`
	ServerURL       string      `json:"serverUrl"`
	AuthMode        string      `json:"authMode"` // "apikey" or "password"
	APIKey          string      `json:"apiKey"`
	Username        string      `json:"username"`
	AccessToken     string      `json:"accessToken"`
	RefreshToken    string      `json:"refreshToken"`
	DeviceLabel     string      `json:"deviceLabel"`
	LockscreenCover bool        `json:"lockscreenCover"`
	LockscreenScope string      `json:"lockscreenScope,omitempty"`
	LockscreenBook  string      `json:"lockscreenBook,omitempty"`
	Reader          ReaderPrefs `json:"reader"`
}

func defaultConfig() Config {
	return Config{
		ServerURL:   "",
		AuthMode:    "password",
		DeviceLabel: "Kindle",
		Reader: ReaderPrefs{
			FontFamily: "serif",
			FontSize:   40,
			LineHeight: 1.58,
			MarginX:    56,
			MarginY:    40,
			PdfCrop:    true,
			PdfDpi:     170,
			PdfZoom:    100,
			ViewMode:   "grid",
		},
	}
}

type ConfigStore struct {
	loadErr error
	mu      sync.RWMutex
	path    string
	cfg     Config
}

func NewConfigStore(dataDir string) *ConfigStore {
	cs := &ConfigStore{
		path: filepath.Join(dataDir, "config.json"),
		cfg:  defaultConfig(),
	}
	cs.load()
	return cs
}

func (cs *ConfigStore) load() {
	b, err := os.ReadFile(cs.path)
	if os.IsNotExist(err) {
		cs.loadErr = cs.Save(cs.cfg)
		return
	}
	c := defaultConfig()
	if err != nil || strings.TrimSpace(string(b)) == "null" || json.Unmarshal(b, &c) != nil {
		cs.loadErr = fmt.Errorf("no se pudo leer config.json, se conserva el original")
		return
	}
	c.ServerURL = normalizeServerURL(c.ServerURL)
	if c.Reader.FontSize < 24 || c.Reader.FontSize > 76 {
		c.Reader.FontSize = 40
	}
	if c.Reader.LineHeight < 1.0 || c.Reader.LineHeight > 2.5 {
		c.Reader.LineHeight = 1.6
	}
	if c.Reader.PdfDpi < 96 || c.Reader.PdfDpi > 300 {
		c.Reader.PdfDpi = 170
	}
	if c.Reader.PdfZoom < 80 || c.Reader.PdfZoom > 250 {
		c.Reader.PdfZoom = 100
	}
	c.Reader = c.Reader.normalized()
	if c.DeviceLabel == "" {
		c.DeviceLabel = "Kindle"
	}
	cs.cfg = c
}

func (cs *ConfigStore) Get() Config {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	return cs.cfg
}

func (cs *ConfigStore) Save(c Config) error {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.loadErr != nil {
		return cs.loadErr
	}
	c.ServerURL = normalizeServerURL(c.ServerURL)
	if c.DeviceLabel == "" {
		c.DeviceLabel = "Kindle"
	}
	if err := atomicWriteJSON(cs.path, c); err != nil {
		return err
	}
	cs.cfg = c
	return nil
}

// Mutate updates fields without overwriting settings committed concurrently.
func (cs *ConfigStore) Mutate(edit func(*Config) bool) (bool, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.loadErr != nil {
		return false, cs.loadErr
	}
	next := cs.cfg
	if !edit(&next) {
		return false, nil
	}
	if err := atomicWriteJSON(cs.path, next); err != nil {
		return false, err
	}
	cs.cfg = next
	return true, nil
}

func (c Config) authBinding() string {
	// All inputs are local, and the binding never leaves config.json. The
	// binding prevents a manual USB edit of the credentials or URL from
	// accidentally reusing another account's previously verified identity.
	fields := []string{normalizeServerURL(c.ServerURL), c.AuthMode, c.APIKey, c.AccessToken, c.RefreshToken}
	data, _ := json.Marshal(fields)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (c Config) progressScope() string {
	if c.ServerURL == "" || c.ProgressUserID <= 0 || c.ProgressBinding != c.authBinding() {
		return ""
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d", normalizeServerURL(c.ServerURL), c.ProgressUserID)))
	return hex.EncodeToString(sum[:])
}

func (c *Config) verifyProgressOwner(id int) {
	c.ProgressUserID = id
	c.ProgressBinding = ""
	if id > 0 {
		c.ProgressBinding = c.authBinding()
	}
}

func (c *Config) clearAuth() {
	c.AuthEpoch++
	c.APIKey = ""
	c.AccessToken = ""
	c.RefreshToken = ""
	c.Username = ""
	c.LockscreenScope = ""
	c.LockscreenBook = ""
	c.verifyProgressOwner(0)
}

func (c Config) sameAuthSession(other Config) bool {
	return c.AuthEpoch == other.AuthEpoch && c.ServerURL == other.ServerURL && c.AuthMode == other.AuthMode &&
		c.APIKey == other.APIKey && c.Username == other.Username
}

func (r ReaderPrefs) normalized() ReaderPrefs {
	r.FontSize = min(76, max(24, r.FontSize))
	r.LineHeight = min(2.4, max(1.1, r.LineHeight))
	r.PdfDpi = min(260, max(100, r.PdfDpi))
	r.PdfZoom = min(250, max(80, r.PdfZoom))
	if r.ViewMode != "list" {
		r.ViewMode = "grid"
	}
	if r.MarginX < 0 || r.MarginX > 160 {
		r.MarginX = defaultConfig().Reader.MarginX
	}
	if r.MarginY < 0 || r.MarginY > 160 {
		r.MarginY = defaultConfig().Reader.MarginY
	}
	return r
}

var errReaderPrefs = fmt.Errorf("ajustes de lectura inválidos")

// Merge only the changed fields under the config lock. A view switch should
// not write back an old copy of the active reader's typography or PDF options.
func (cs *ConfigStore) UpdateReader(patch json.RawMessage) error {
	updated, err := cs.Mutate(func(cfg *Config) bool {
		if len(patch) == 0 || patch[0] != '{' || json.Unmarshal(patch, &cfg.Reader) != nil {
			return false
		}
		cfg.Reader = cfg.Reader.normalized()
		return true
	})
	if err == nil && !updated {
		return errReaderPrefs
	}
	return err
}

func normalizeServerURL(u string) string {
	u = strings.TrimSpace(u)
	u = strings.TrimRight(u, "/")
	if u != "" && !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		u = "https://" + u
	}
	return u
}

func atomicWriteJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(path, b)
}

func atomicWriteFile(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp, path)
}
