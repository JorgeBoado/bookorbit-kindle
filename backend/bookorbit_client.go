package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

//go:embed cacerts.pem
var embeddedCACerts []byte

type BookOrbitClient struct {
	cfgStore   *ConfigStore
	http       *http.Client
	dlHttp     *http.Client
	authMu     sync.Mutex
	refreshing *sessionRefresh
}

// Parallel cover, catalog and sync requests may all receive a 401 at wake.
// Share the failed attempt too, without caching an error for later retries.
type sessionRefresh struct {
	epoch   uint64
	binding string
	done    chan struct{}
	err     error
}

func NewBookOrbitClient(cfgStore *ConfigStore) *BookOrbitClient {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	pool.AppendCertsFromPEM(embeddedCACerts)

	tr := &http.Transport{
		MaxIdleConns:        10,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 12 * time.Second,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool},
	}
	return &BookOrbitClient{
		cfgStore: cfgStore,
		http:     &http.Client{Transport: tr, Timeout: 20 * time.Second},
		dlHttp:   &http.Client{Transport: tr, Timeout: 10 * time.Minute},
	}
}

// ---- BookOrbit API DTOs ----

type AuthMeResponse struct {
	ID          int    `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"displayName,omitempty"`
	Name        string `json:"name,omitempty"`
	Email       string `json:"email,omitempty"`
	Role        string `json:"role,omitempty"`
}

type LoginResponse struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	SessionID    int    `json:"sessionId"`
}

type BookFileRef struct {
	ID        int    `json:"id"`
	Format    string `json:"format"`
	Role      string `json:"role"`
	SizeBytes *int64 `json:"sizeBytes"`
}

type ReadStatusObj struct {
	Status     string  `json:"status"`
	UpdatedAt  string  `json:"updatedAt,omitempty"`
	StartedAt  *string `json:"startedAt,omitempty"`
	FinishedAt *string `json:"finishedAt,omitempty"`
}

type BookCard struct {
	CollectionIDs   []int          `json:"collectionIds,omitempty"`
	Genres          []string       `json:"genres,omitempty"`
	ID              int            `json:"id"`
	LibraryID       int            `json:"libraryId,omitempty"`
	Title           string         `json:"title"`
	Subtitle        string         `json:"subtitle,omitempty"`
	Authors         []string       `json:"authors"`
	SeriesName      string         `json:"seriesName,omitempty"`
	SeriesIndex     any            `json:"seriesIndex,omitempty"`
	Files           []BookFileRef  `json:"files"`
	PublishedYear   *int           `json:"publishedYear,omitempty"`
	Language        string         `json:"language,omitempty"`
	ReadingProgress *float64       `json:"readingProgress"`
	ReadStatus      *ReadStatusObj `json:"readStatus"`
	AddedAt         string         `json:"addedAt,omitempty"`
	UpdatedAt       string         `json:"updatedAt,omitempty"`
	HasCover        bool           `json:"hasCover"`
	CoverVersion    string         `json:"coverVersion,omitempty"`
	PageCount       *int           `json:"pageCount,omitempty"`
	Description     string         `json:"description,omitempty"`
}

type BooksPage struct {
	Items []BookCard `json:"items"`
	Total int        `json:"total"`
	Page  int        `json:"page"`
	Size  int        `json:"size"`
}

type CollectionItem struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	BookCount   int    `json:"bookCount"`
}

type LibraryItem struct {
	ID           int    `json:"id"`
	Name         string `json:"name"`
	Icon         string `json:"icon,omitempty"`
	DisplayOrder int    `json:"displayOrder,omitempty"`
	BookCount    int    `json:"bookCount,omitempty"`
}

type ReadingTextPos struct {
	CFI       *string `json:"cfi"`
	Page      *int    `json:"page"`
	UpdatedAt *string `json:"updatedAt,omitempty"`
}

type ReadingProgressEntry struct {
	FileID     int            `json:"fileId"`
	Percentage float64        `json:"percentage"`
	UpdatedAt  *string        `json:"updatedAt"`
	Text       ReadingTextPos `json:"text"`
}

type ReadingProgressListResp struct {
	Items []ReadingProgressEntry `json:"items"`
}

type ReadingProgressWrite struct {
	FileID     int     `json:"fileId"`
	Kind       string  `json:"kind,omitempty"`
	Percentage float64 `json:"percentage"`
	EditedAt   string  `json:"editedAt,omitempty"`
	Text       *struct {
		CFI  *string `json:"cfi,omitempty"`
		Page *int    `json:"page,omitempty"`
	} `json:"text,omitempty"`
}

type ReadingProgressWriteReq struct {
	Writes []ReadingProgressWrite `json:"writes"`
}

type ReadingProgressWriteResult struct {
	FileID   int                  `json:"fileId"`
	Status   string               `json:"status"` // "saved" or "superseded"
	Progress ReadingProgressEntry `json:"progress"`
}

type ReadingProgressWriteResp struct {
	Results []ReadingProgressWriteResult `json:"results"`
}

// ---- Auth helpers ----

func (c *BookOrbitClient) baseURL() (string, error) {
	cfg := c.cfgStore.Get()
	if cfg.ServerURL == "" {
		return "", errors.New("serverUrl no configurado")
	}
	return cfg.ServerURL, nil
}

func applyAuth(req *http.Request, cfg Config) error {
	if cfg.AuthMode == "apikey" || (cfg.APIKey != "" && cfg.AccessToken == "") {
		if cfg.APIKey == "" {
			return errors.New("sin credenciales configuradas")
		}
		req.Header.Set("X-Api-Key", cfg.APIKey)
		return nil
	}
	if cfg.AccessToken != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.AccessToken)
		return nil
	}
	if cfg.APIKey != "" {
		req.Header.Set("X-Api-Key", cfg.APIKey)
		return nil
	}
	return errors.New("sin sesión iniciada")
}

var errSessionRejected = errors.New("HTTP 401: sesión expirada o credenciales inválidas")
var errRefreshUnavailable = errors.New("no se pudo renovar la sesión con el servidor")

func (c *BookOrbitClient) tryRefreshToken(expected Config) (Config, error) {
	c.authMu.Lock()
	cfg := c.cfgStore.Get()
	if !cfg.sameAuthSession(expected) || cfg.AuthMode == "apikey" {
		c.authMu.Unlock()
		return Config{}, errSessionRejected
	}
	if cfg.AccessToken != "" && cfg.AccessToken != expected.AccessToken {
		c.authMu.Unlock()
		return cfg, nil
	}
	if cfg.RefreshToken == "" || cfg.ServerURL == "" {
		c.authMu.Unlock()
		return Config{}, errSessionRejected
	}
	binding := cfg.authBinding()
	if pending := c.refreshing; pending != nil && pending.epoch == cfg.AuthEpoch && pending.binding == binding {
		c.authMu.Unlock()
		<-pending.done
		if pending.err != nil {
			return Config{}, pending.err
		}
		current := c.cfgStore.Get()
		if !current.sameAuthSession(expected) || current.AccessToken == "" {
			return Config{}, errSessionRejected
		}
		return current, nil
	}
	attempt := &sessionRefresh{epoch: cfg.AuthEpoch, binding: binding, done: make(chan struct{})}
	c.refreshing = attempt
	c.authMu.Unlock()

	fresh, err := c.refreshToken(cfg)
	c.authMu.Lock()
	attempt.err = err
	if c.refreshing == attempt {
		c.refreshing = nil
	}
	close(attempt.done)
	c.authMu.Unlock()
	return fresh, err
}

func (c *BookOrbitClient) refreshToken(cfg Config) (Config, error) {
	// RefreshDto strictly accepts only { "refreshToken": "..." }
	body, _ := json.Marshal(map[string]string{
		"refreshToken": cfg.RefreshToken,
	})
	req, err := http.NewRequest("POST", cfg.ServerURL+"/api/v1/auth/refresh", bytes.NewReader(body))
	if err != nil {
		return Config{}, errRefreshUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return Config{}, errRefreshUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return Config{}, errSessionRejected
	}
	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		return Config{}, fmt.Errorf("%w (HTTP %d)", errRefreshUnavailable, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return Config{}, errRefreshUnavailable
	}
	var lr LoginResponse
	if err := json.Unmarshal(raw, &lr); err != nil || lr.AccessToken == "" {
		return Config{}, errRefreshUnavailable
	}
	changed, err := c.cfgStore.Mutate(func(current *Config) bool {
		if !current.sameAuthSession(cfg) || current.authBinding() != cfg.authBinding() {
			return false
		}
		verified := current.progressScope() != ""
		current.AccessToken = lr.AccessToken
		if lr.RefreshToken != "" {
			current.RefreshToken = lr.RefreshToken
		}
		if verified {
			current.verifyProgressOwner(current.ProgressUserID)
		}
		cfg = *current
		return true
	})
	if err != nil {
		return Config{}, errors.New("no se pudo guardar la sesión renovada")
	}
	if !changed {
		return Config{}, errSessionRejected
	}
	return cfg, nil
}

// Only use exp to schedule refresh. The server verifies credentials.
func needsRefresh(cfg Config) bool {
	if cfg.AuthMode == "apikey" || cfg.RefreshToken == "" {
		return false
	}
	if cfg.AccessToken == "" {
		return true
	}
	parts := strings.Split(cfg.AccessToken, ".")
	if len(parts) != 3 {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct{ Exp int64 }
	return err == nil && json.Unmarshal(payload, &claims) == nil && claims.Exp > 0 && claims.Exp <= time.Now().Unix()+45
}

func (c *BookOrbitClient) doJSON(method, path string, reqBody any, out any) error {
	cfg := c.cfgStore.Get()
	if cfg.ServerURL == "" {
		return errors.New("serverUrl no configurado")
	}
	var refreshErr error
	if needsRefresh(cfg) {
		updated, err := c.tryRefreshToken(cfg)
		if err == nil {
			cfg = updated
		} else if cfg.AccessToken == "" {
			return err
		} else {
			// A proactive refresh may fail while the access token still works.
			refreshErr = err
		}
	}
	var err error

	var payload []byte
	if reqBody != nil {
		payload, err = json.Marshal(reqBody)
		if err != nil {
			return err
		}
	}

	attempt := func() (*http.Response, error) {
		var rdr io.Reader
		if payload != nil {
			rdr = bytes.NewReader(payload)
		}
		req, err := http.NewRequest(method, cfg.ServerURL+path, rdr)
		if err != nil {
			return nil, err
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Accept", "application/json")
		if err := applyAuth(req, cfg); err != nil {
			return nil, err
		}
		return c.http.Do(req)
	}

	resp, err := attempt()
	if err != nil {
		return err
	}
	if resp.StatusCode == 401 {
		resp.Body.Close()
		if refreshErr != nil {
			return refreshErr
		}
		cfg, err = c.tryRefreshToken(cfg)
		if err != nil {
			return err
		}
		resp, err = attempt()
		if err != nil {
			return err
		}
	}
	defer resp.Body.Close()

	const maxJSON = 16 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxJSON+1))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(raw))
		if len(msg) > 220 {
			msg = msg[:220]
		}
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
	}
	if len(raw) > maxJSON {
		return errors.New("respuesta de BookOrbit demasiado grande")
	}
	if out != nil {
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
			// Status changes and request actions may intentionally return 204.
			_, action := out.(*json.RawMessage)
			if resp.StatusCode == http.StatusNoContent && (method == "PATCH" || action && method == "POST") {
				return nil
			}
			return errors.New("respuesta vacía de BookOrbit")
		}
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("json decode error: %w", err)
		}
	}
	return nil
}

// ---- Public methods ----

func (c *BookOrbitClient) LoginPassword(serverURL, username, password string) (*AuthMeResponse, error) {
	cfg := c.cfgStore.Get()
	if serverURL != "" {
		cfg.ServerURL = normalizeServerURL(serverURL)
	}
	if cfg.ServerURL == "" {
		return nil, errors.New("URL del servidor vacía")
	}

	body, _ := json.Marshal(map[string]string{
		"username":    username,
		"password":    password,
		"clientKind":  "native",
		"deviceLabel": cfg.DeviceLabel,
	})
	req, err := http.NewRequest("POST", cfg.ServerURL+"/api/v1/auth/login", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, authStatusError(resp.StatusCode)
	}
	var lr LoginResponse
	if err := json.Unmarshal(raw, &lr); err != nil || lr.AccessToken == "" {
		return nil, errors.New("respuesta de login inesperada")
	}
	cfg.clearAuth()
	cfg.AuthMode = "password"
	cfg.AccessToken = lr.AccessToken
	cfg.RefreshToken = lr.RefreshToken
	me, err := c.verifyCandidate(cfg)
	if err != nil {
		return nil, err
	}
	_, err = c.cfgStore.Mutate(func(current *Config) bool {
		current.clearAuth()
		current.ServerURL = cfg.ServerURL
		current.AuthMode = cfg.AuthMode
		current.Username = username
		if me.Username != "" {
			current.Username = me.Username
		}
		current.AccessToken = cfg.AccessToken
		current.RefreshToken = cfg.RefreshToken
		current.verifyProgressOwner(me.ID)
		return true
	})
	return me, err
}

func authStatusError(code int) error {
	if code == http.StatusUnauthorized {
		return errSessionRejected
	}
	if code == http.StatusForbidden {
		return errors.New("HTTP 403: acceso denegado por el servidor")
	}
	return fmt.Errorf("no se pudo verificar la cuenta (HTTP %d)", code)
}

// Check a new login without publishing it to background jobs or replacing the
// current account on disk. A candidate must never refresh the current session.
func (c *BookOrbitClient) verifyCandidate(cfg Config) (*AuthMeResponse, error) {
	if cfg.ServerURL == "" {
		return nil, errors.New("URL del servidor vacía")
	}
	req, err := http.NewRequest(http.MethodGet, cfg.ServerURL+"/api/v1/auth/me", nil)
	if err != nil {
		return nil, err
	}
	if err = applyAuth(req, cfg); err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, authStatusError(resp.StatusCode)
	}
	var me AuthMeResponse
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&me) != nil || me.ID <= 0 {
		return nil, errors.New("el servidor no confirmó la identidad de la cuenta")
	}
	return &me, nil
}

func (c *BookOrbitClient) AuthMe() (*AuthMeResponse, error) {
	var me AuthMeResponse
	if err := c.doJSON("GET", "/api/v1/auth/me", nil, &me); err != nil {
		return nil, err
	}
	if me.ID <= 0 {
		return nil, errors.New("el servidor no confirmó la identidad de la cuenta")
	}
	return &me, nil
}

func (c *BookOrbitClient) ListLibraries() ([]LibraryItem, error) {
	var res []LibraryItem
	if err := c.doJSON("GET", "/api/v1/libraries", nil, &res); err != nil {
		return nil, err
	}
	return res, nil
}

func (c *BookOrbitClient) QueryBooks(q string, sortField, sortDir string, page, size int, libraryID, collectionID int, formatFilter string) (*BooksPage, error) {
	if size <= 0 {
		size = 9
	}
	if sortField == "" {
		sortField = "lastReadAt"
	}
	if sortDir == "" {
		sortDir = "desc"
	}
	body := map[string]any{
		"sort": []map[string]string{
			{"field": sortField, "dir": sortDir},
		},
		"pagination": map[string]int{
			"page": page,
			"size": size,
		},
	}
	if strings.TrimSpace(q) != "" {
		body["q"] = strings.TrimSpace(q)
	}
	// Apply server-side format filter so every page of 9 books is filled with EPUB/PDF!
	var fmts []string
	switch strings.ToLower(strings.TrimSpace(formatFilter)) {
	case "epub":
		fmts = []string{"epub", "kepub"}
	case "pdf":
		fmts = []string{"pdf"}
	default:
		fmts = []string{"epub", "kepub", "pdf"}
	}
	body["filter"] = map[string]any{
		"type": "group",
		"join": "AND",
		"rules": []map[string]any{
			{
				"type":     "rule",
				"field":    "format",
				"operator": "includesAny",
				"value":    fmts,
			},
		},
	}

	path := "/api/v1/books/query"
	if collectionID > 0 {
		path = fmt.Sprintf("/api/v1/collections/%d/books/query", collectionID)
	} else if libraryID > 0 {
		path = fmt.Sprintf("/api/v1/libraries/%d/books", libraryID)
	}
	session := c.cfgStore.Get()
	var res BooksPage
	if err := c.doJSON("POST", path, body, &res); err != nil {
		// Only drop the filter when the server rejects the schema.
		switch {
		case strings.HasPrefix(err.Error(), "HTTP 400:"), strings.HasPrefix(err.Error(), "HTTP 422:"):
			delete(body, "filter")
		case strings.HasPrefix(err.Error(), "HTTP 4"):
			return nil, err
		default:
			// The first request after wake may hit a stale Wi-Fi connection.
			c.http.CloseIdleConnections()
			time.Sleep(650 * time.Millisecond)
		}
		if !session.sameAuthSession(c.cfgStore.Get()) {
			return nil, errors.New("cambió la cuenta durante la consulta")
		}
		res = BooksPage{}
		if err2 := c.doJSON("POST", path, body, &res); err2 != nil {
			return nil, err2
		}
	}
	if res.Items == nil || res.Total < 0 {
		return nil, errors.New("catálogo incompleto")
	}
	return &res, nil
}

// Detail endpoints return author records and coverSource, whereas catalog
// cards use plain author names and hasCover. Accept both representations.
func (c *BookOrbitClient) GetBookDetail(bookID int) (*BookCard, error) {
	var detail struct {
		BookCard
		Authors     []json.RawMessage `json:"authors"`
		CoverSource string
		Collections []CollectionItem
	}
	if err := c.doJSON("GET", fmt.Sprintf("/api/v1/books/%d", bookID), nil, &detail); err != nil {
		return nil, err
	}
	card := detail.BookCard
	if card.ID <= 0 || card.ID != bookID {
		return nil, errors.New("ficha de libro incompleta")
	}
	card.HasCover = card.HasCover || detail.CoverSource != ""
	for _, raw := range detail.Authors {
		var name string
		if json.Unmarshal(raw, &name) != nil {
			var author struct{ Name string }
			if err := json.Unmarshal(raw, &author); err != nil {
				continue
			}
			name = author.Name
		}
		if name = strings.TrimSpace(name); name != "" {
			card.Authors = append(card.Authors, name)
		}
	}
	if detail.Collections != nil {
		card.CollectionIDs = make([]int, 0, len(detail.Collections))
		for _, c := range detail.Collections {
			if c.ID > 0 {
				card.CollectionIDs = append(card.CollectionIDs, c.ID)
			}
		}
	}
	return &card, nil
}

func (c *BookOrbitClient) SetBookStatus(bookID int, status string) (map[string]any, error) {
	var res map[string]any
	body := map[string]string{"status": status}
	if err := c.doJSON("PATCH", fmt.Sprintf("/api/v1/books/%d/status", bookID), body, &res); err != nil {
		return nil, err
	}
	return res, nil
}

func (c *BookOrbitClient) ListCollections() ([]CollectionItem, error) {
	var res []CollectionItem
	if err := c.doJSON("GET", "/api/v1/collections", nil, &res); err != nil {
		return nil, err
	}
	return res, nil
}

func (c *BookOrbitClient) GetReadingProgress(fileID int) (*ReadingProgressEntry, error) {
	var resp ReadingProgressListResp
	if err := c.doJSON("GET", fmt.Sprintf("/api/v1/reading-progress?fileId=%d", fileID), nil, &resp); err != nil {
		return nil, err
	}
	if resp.Items == nil {
		return nil, errors.New("respuesta de progreso incompleta")
	}
	if len(resp.Items) == 0 {
		return nil, nil
	}
	if len(resp.Items) != 1 || resp.Items[0].FileID != fileID {
		return nil, errors.New("respuesta de progreso para otro archivo")
	}
	return &resp.Items[0], nil
}

func (c *BookOrbitClient) PutReadingProgress(writes []ReadingProgressWrite) (*ReadingProgressWriteResp, error) {
	var resp ReadingProgressWriteResp
	if err := c.doJSON("PUT", "/api/v1/reading-progress", ReadingProgressWriteReq{Writes: writes}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// A reverse proxy can return a login page with status 200. Only use the
// response after decoding it, and try the other size for missing/broken images.
func (c *BookOrbitClient) fetchCover(cfg Config, bookID int, full bool) ([]byte, error) {
	if cfg.ServerURL == "" {
		return nil, errors.New("serverUrl no configurado")
	}
	variants := []string{"thumbnail", "cover"}
	if full {
		variants[0], variants[1] = variants[1], variants[0]
	}
	refreshed := false
	var lastErr error
	for _, variant := range variants {
		url := fmt.Sprintf("%s/api/v1/books/%d/%s", cfg.ServerURL, bookID, variant)
		fetch := func() (*http.Response, error) {
			req, err := http.NewRequest(http.MethodGet, url, nil)
			if err != nil {
				return nil, err
			}
			if err := applyAuth(req, cfg); err != nil {
				return nil, err
			}
			return c.http.Do(req)
		}
		resp, err := fetch()
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized && !refreshed {
			resp.Body.Close()
			cfg, err = c.tryRefreshToken(cfg)
			if err != nil {
				return nil, err
			}
			refreshed = true
			resp, err = fetch()
			if err != nil {
				return nil, err
			}
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusUnsupportedMediaType {
				continue
			}
			return nil, lastErr
		}
		limit := int64(8 << 20)
		if variant == "cover" {
			limit = 12 << 20
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		if int64(len(raw)) > limit {
			lastErr = errors.New("portada demasiado grande")
			continue
		}
		encoded, err := renderCover(raw, full)
		if err == nil {
			return encoded, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func (c *BookOrbitClient) openDownload(cfg Config, fileID int) (*http.Response, error) {
	if cfg.ServerURL == "" {
		return nil, errors.New("serverUrl no configurado")
	}
	attempt := func() (*http.Response, string, error) {
		req, err := http.NewRequest("GET", fmt.Sprintf("%s/api/v1/books/files/%d/download", cfg.ServerURL, fileID), nil)
		if err != nil {
			return nil, "", err
		}
		usedToken := cfg.AccessToken
		if err := applyAuth(req, cfg); err != nil {
			return nil, "", err
		}
		resp, err := c.dlHttp.Do(req)
		return resp, usedToken, err
	}
	resp, usedToken, err := attempt()
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == 401 {
		resp.Body.Close()
		cfg.AccessToken = usedToken
		if fresh, refreshErr := c.tryRefreshToken(cfg); refreshErr == nil {
			cfg = fresh
			resp, _, err = attempt()
			if err != nil {
				return nil, err
			}
		} else {
			return nil, refreshErr
		}
	}
	if resp.StatusCode != 200 {
		resp.Body.Close()
		return nil, fmt.Errorf("descarga fallida (HTTP %d)", resp.StatusCode)
	}
	return resp, nil
}

// MatchesDownloadedFile compares the whole authenticated remote edition
// without writing a second copy or accepting a matching file ID as evidence.
func (c *BookOrbitClient) MatchesDownloadedFile(cfg Config, fileID int, localPath string) (bool, error) {
	file, err := os.Open(localPath)
	if err != nil {
		return false, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return false, fmt.Errorf("el archivo local no es un libro válido")
	}
	localHash := sha256.New()
	n, err := io.Copy(localHash, io.LimitReader(file, info.Size()+1))
	if err != nil || n != info.Size() {
		return false, err
	}
	resp, err := c.openDownload(cfg, fileID)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.ContentLength >= 0 && resp.ContentLength != n {
		return false, nil
	}
	remoteHash := sha256.New()
	got, err := io.Copy(remoteHash, io.LimitReader(resp.Body, n+1))
	return got == n && bytes.Equal(localHash.Sum(nil), remoteHash.Sum(nil)), err
}

// A reverse proxy or captive Wi-Fi login may return HTML with HTTP 200.
// Inspect the complete temporary file before publishing a successful download.
func checkBookDownload(file *os.File, name string, size int64) error {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".epub":
		if z, err := zip.NewReader(file, size); err == nil {
			for _, f := range z.File {
				if strings.HasSuffix(strings.ToLower(f.Name), ".opf") && f.UncompressedSize64 > 0 {
					return nil
				}
			}
		}
		return errors.New("la descarga no contiene un EPUB válido")
	case ".pdf":
		var header [1024]byte
		n, _ := file.ReadAt(header[:], 0)
		if bytes.Contains(header[:n], []byte("%PDF-")) {
			return nil
		}
		return errors.New("la descarga no contiene un PDF válido")
	}
	return errors.New("formato de descarga no compatible")
}

func (c *BookOrbitClient) DownloadFile(cfg Config, fileID int, destPath string, onProgress func(downloaded, total int64)) (int64, error) {
	resp, err := c.openDownload(cfg, fileID)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
		return 0, err
	}
	tmp := destPath + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return 0, err
	}

	total := resp.ContentLength
	var written int64
	buf := make([]byte, 64*1024)
	lastReport := time.Now()
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				f.Close()
				_ = os.Remove(tmp)
				return 0, werr
			}
			written += int64(n)
			if onProgress != nil && time.Since(lastReport) > 150*time.Millisecond {
				onProgress(written, total)
				lastReport = time.Now()
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			f.Close()
			_ = os.Remove(tmp)
			return 0, rerr
		}
	}
	err = checkBookDownload(f, destPath, written)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err = errors.Join(err, closeErr); err != nil {
		_ = os.Remove(tmp)
		return 0, err
	}
	if onProgress != nil {
		onProgress(written, total)
	}
	if err := os.Rename(tmp, destPath); err != nil {
		_ = os.Remove(tmp)
		return 0, err
	}
	return written, nil
}

// PickReadableFile chooses the best EPUB or PDF file from a BookCard's files list.
func PickReadableFile(files []BookFileRef, format string) *BookFileRef {
	var bestEPUB, bestPDF *BookFileRef
	for i := range files {
		f := &files[i]
		fmtLower := strings.ToLower(strings.TrimSpace(f.Format))
		if f.ID <= 0 {
			continue
		}
		if f.Role != "" && f.Role != "primary" && f.Role != "content" {
			continue
		}
		if fmtLower == "epub" || fmtLower == "kepub" {
			if bestEPUB == nil || f.Role == "primary" {
				bestEPUB = f
			}
		} else if fmtLower == "pdf" {
			if bestPDF == nil || f.Role == "primary" {
				bestPDF = f
			}
		}
	}
	if format == "epub" || format != "pdf" && bestEPUB != nil {
		return bestEPUB
	}
	return bestPDF
}
