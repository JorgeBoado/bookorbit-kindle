package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type LockscreenManager struct {
	mu                              sync.Mutex
	cfgStore                        *ConfigStore
	client                          *BookOrbitClient
	coverPath, statePath, fbinkPath string
	serial                          uint64
	waitCmd                         *exec.Cmd
	lastError                       string
}

func NewLockscreenManager(cfgStore *ConfigStore, client *BookOrbitClient, dataDir, fbinkPath string) *LockscreenManager {
	return &LockscreenManager{cfgStore: cfgStore, client: client,
		coverPath: filepath.Join(dataDir, "lockscreen_cover.png"),
		statePath: "/tmp/bookorbit_blanket_orig", fbinkPath: fbinkPath}
}

func (lm *LockscreenManager) resolveFbink() string {
	for _, p := range []string{lm.fbinkPath, "/var/local/bookorbit/fbink", "/mnt/us/bookorbit/bin/fbink", "/mnt/us/koreader/fbink", "fbink"} {
		if p != "" {
			if full, err := exec.LookPath(p); err == nil {
				return full
			}
		}
	}
	return ""
}

func (lm *LockscreenManager) IsKindleEnv() bool {
	for _, name := range []string{"lipc-wait-event", "lipc-get-prop", "lipc-set-prop"} {
		if _, err := exec.LookPath(name); err != nil {
			return false
		}
	}
	return lm.resolveFbink() != ""
}

func (lm *LockscreenManager) hasCover(cfg Config) bool {
	scope := cfg.progressScope()
	if cfg.LockscreenBook == "" || scope == "" || cfg.LockscreenScope != "" && cfg.LockscreenScope != scope {
		return false
	}
	f, err := os.Open(lm.coverPath)
	if err != nil {
		return false
	}
	defer f.Close()
	_, err = png.DecodeConfig(f)
	return err == nil
}

func (lm *LockscreenManager) Status() map[string]any {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	cfg := lm.cfgStore.Get()
	hasCover := lm.hasCover(cfg)
	title := ""
	if hasCover {
		title = cfg.LockscreenBook
	}
	return map[string]any{"enabled": cfg.LockscreenCover, "active": lm.waitCmd != nil, "supported": lm.IsKindleEnv(),
		"hasCover": hasCover, "currentBook": title, "error": lm.lastError}
}

var errNoLockscreen = errors.New("faltan las herramientas de pantalla de bloqueo del Kindle")
var errStaleCover = errors.New("cambió el libro o la cuenta")

// Reserve the sequence number before starting a goroutine so a slow cover
// can never replace a later selection or undo a user disabling the feature.
func (lm *LockscreenManager) requestCover(cfg Config, bookID int, title string, automatic bool) error {
	lm.mu.Lock()
	if !lm.IsKindleEnv() {
		lm.mu.Unlock()
		return errNoLockscreen
	}
	current := lm.cfgStore.Get()
	if cfg.progressScope() == "" || !current.sameAuthSession(cfg) || (automatic && !current.LockscreenCover) {
		lm.mu.Unlock()
		return errStaleCover
	}
	lm.serial++
	request := lm.serial
	lm.mu.Unlock()

	update := func() error {
		raw, err := lm.client.FetchFullCoverBytes(cfg, bookID)
		if err != nil || len(raw) == 0 {
			return errors.New("no se pudo descargar la portada")
		}
		lm.mu.Lock()
		defer lm.mu.Unlock()
		if request != lm.serial || !lm.cfgStore.Get().sameAuthSession(cfg) {
			return errStaleCover
		}
		rendered, err := renderLockscreenPNG(raw, 1080, 1440)
		if err != nil {
			return fmt.Errorf("error procesando portada: %w", err)
		}
		old, err := os.ReadFile(lm.coverPath)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err := atomicWriteFile(lm.coverPath, rendered); err != nil {
			return err
		}
		started := lm.waitCmd == nil
		err = lm.startLocked()
		if err == nil {
			var saved bool
			saved, err = lm.cfgStore.Mutate(func(c *Config) bool {
				if !c.sameAuthSession(cfg) || c.progressScope() != cfg.progressScope() {
					return false
				}
				c.LockscreenCover = true
				c.LockscreenScope = cfg.progressScope()
				c.LockscreenBook = title
				if c.LockscreenBook == "" {
					c.LockscreenBook = "Libro"
				}
				return true
			})
			if !saved && err == nil {
				err = errStaleCover
			}
		}
		if err != nil {
			if started {
				err = errors.Join(err, lm.stopLocked())
			}
			if old == nil {
				return errors.Join(err, os.Remove(lm.coverPath))
			}
			return errors.Join(err, atomicWriteFile(lm.coverPath, old))
		}
		lm.lastError = ""
		return nil
	}
	if !automatic {
		return update()
	}
	go func() {
		if err := update(); err != nil && !errors.Is(err, errStaleCover) {
			lm.mu.Lock()
			if request == lm.serial {
				lm.lastError = "No se pudo actualizar la portada"
			}
			lm.mu.Unlock()
		}
	}()
	return nil
}

// Reconcile startup and account changes, including a previous unclean exit.
// Never unload the original screensaver without a usable image.
func (lm *LockscreenManager) StartIfEnabled() {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	lm.serial++
	cfg := lm.cfgStore.Get()
	var err error
	if cfg.LockscreenCover && lm.hasCover(cfg) && lm.IsKindleEnv() {
		err = lm.startLocked()
	} else {
		err = lm.stopLocked()
	}
	lm.lastError = ""
	if err != nil {
		lm.lastError = err.Error()
		log.Printf("lockscreen: %v", err)
	}
}

func (lm *LockscreenManager) SetEnabled(on bool) error {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	if on && !lm.IsKindleEnv() {
		return errNoLockscreen
	}
	lm.serial++
	cfg := lm.cfgStore.Get()
	previous := lm.waitCmd != nil
	if on && lm.hasCover(cfg) {
		if err := lm.startLocked(); err != nil {
			return err
		}
	} else if err := lm.stopLocked(); err != nil {
		return err
	}
	_, err := lm.cfgStore.Mutate(func(c *Config) bool { c.LockscreenCover = on; return true })
	if err != nil {
		if previous && lm.hasCover(cfg) {
			return errors.Join(err, lm.startLocked())
		}
		return errors.Join(err, lm.stopLocked())
	}
	lm.lastError = ""
	return nil
}

func (lm *LockscreenManager) Disable() {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	lm.serial++
	if err := lm.stopLocked(); err != nil {
		log.Printf("lockscreen: %v", err)
	}
}

func kindleCommand(name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 250 * time.Millisecond
	if name == "xrefresh" {
		cmd.Env = append(os.Environ(), "DISPLAY=:0")
	}
	return cmd.Output()
}

func blanketModules(raw []byte) []string {
	var mods []string
	for _, tok := range strings.Fields(string(raw)) {
		if tok == "screensaver" || tok == "ad_screensaver" {
			mods = append(mods, tok)
		}
	}
	return mods
}

func (lm *LockscreenManager) startLocked() error {
	if lm.waitCmd != nil {
		return nil
	}
	saved, err := os.ReadFile(lm.statePath)
	if os.IsNotExist(err) {
		state, err := kindleCommand("lipc-get-prop", "com.lab126.blanket", "load")
		if err != nil {
			return errors.New("no se pudo consultar el salvapantallas del Kindle")
		}
		saved = []byte(strings.Join(blanketModules(state), " ") + "\n")
		if err := atomicWriteFile(lm.statePath, saved); err != nil {
			return fmt.Errorf("no se pudo guardar el salvapantallas original: %w", err)
		}
	} else if err != nil {
		return err
	}

	cmd := exec.Command("lipc-wait-event", "-m", "com.lab126.powerd", "goingToScreenSaver,outOfScreenSaver")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	lm.waitCmd = cmd
	go lm.watchLoop(cmd, stdout)
	for _, m := range blanketModules(saved) {
		if _, err := kindleCommand("lipc-set-prop", "com.lab126.blanket", "unload", m); err != nil {
			return errors.Join(errors.New("no se pudo activar la portada"), lm.stopLocked())
		}
	}
	return nil
}

func (lm *LockscreenManager) stopLocked() error {
	if cmd := lm.waitCmd; cmd != nil {
		lm.waitCmd = nil
		_ = cmd.Process.Kill()
	}
	data, err := os.ReadFile(lm.statePath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var restoreErr error
	for _, module := range blanketModules(data) {
		if _, err := kindleCommand("lipc-set-prop", "com.lab126.blanket", "load", module); err != nil {
			restoreErr = errors.Join(restoreErr, fmt.Errorf("no se pudo restaurar %s", module))
		}
	}
	// Keep the recovery record until every module was restored.
	if restoreErr != nil {
		return restoreErr
	}
	return os.Remove(lm.statePath)
}

func (lm *LockscreenManager) watchLoop(cmd *exec.Cmd, stdout io.ReadCloser) {
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		line := scanner.Text()
		lm.mu.Lock()
		if lm.waitCmd != cmd {
			lm.mu.Unlock()
			break
		}
		if strings.Contains(line, "goingToScreenSaver") {
			arg := fmt.Sprintf("file=%s,halign=center,valign=center,w=-1,h=-1", lm.coverPath)
			if _, err := kindleCommand(lm.resolveFbink(), "-q", "-c", "-f", "-g", arg); err != nil {
				lm.lastError = "No se pudo mostrar la portada"
				if err := lm.stopLocked(); err != nil {
					log.Printf("lockscreen: %v", err)
				}
			}
		} else if strings.Contains(line, "outOfScreenSaver") {
			_, _ = kindleCommand(lm.resolveFbink(), "-q", "-k", "-f", "-W", "GC16")
			_, _ = kindleCommand("xrefresh")
		}
		lm.mu.Unlock()
	}
	_ = stdout.Close()
	_ = cmd.Wait()
	lm.mu.Lock()
	defer lm.mu.Unlock()
	if lm.waitCmd == cmd {
		lm.waitCmd = nil
		lm.lastError = "Se interrumpió el servicio de reposo"
		if err := lm.stopLocked(); err != nil {
			log.Printf("lockscreen: %v", err)
		}
	}
}

// renderLockscreenPNG scales a book cover cleanly to a target portrait grayscale PNG (e.g. 1080x1440)
// without stretching: fills edge-to-edge when close to 3:4, or frames cleanly on white otherwise.
func renderLockscreenPNG(raw []byte, dstW, dstH int) ([]byte, error) {
	img, err := decodeCover(raw)
	if err != nil {
		return nil, err
	}
	b := img.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if srcW <= 0 || srcH <= 0 {
		return nil, fmt.Errorf("imagen vacía")
	}

	dst := image.NewGray(image.Rect(0, 0, dstW, dstH))
	// Fill background crisp white
	for i := range dst.Pix {
		dst.Pix[i] = 255
	}

	srcRatio := float64(srcW) / float64(srcH)
	dstRatio := float64(dstW) / float64(dstH)

	// If cover aspect ratio is close to Kindle 3:4 portrait (within 22%), use cover-fill (minimal crop, gorgeous full bleed!)
	var scale float64
	if math.Abs(srcRatio-dstRatio)/dstRatio <= 0.22 {
		scale = math.Max(float64(dstW)/float64(srcW), float64(dstH)/float64(srcH))
	} else {
		// Otherwise preserve 100% of the cover with crisp margins
		scale = math.Min(float64(dstW-40)/float64(srcW), float64(dstH-40)/float64(srcH))
	}

	scaledW := int(math.Round(float64(srcW) * scale))
	scaledH := int(math.Round(float64(srcH) * scale))
	offX := (dstW - scaledW) / 2
	offY := (dstH - scaledH) / 2

	for y := 0; y < dstH; y++ {
		syF := float64(y-offY) / scale
		if syF < 0 || syF >= float64(srcH) {
			continue
		}
		sy := b.Min.Y + int(syF)
		for x := 0; x < dstW; x++ {
			sxF := float64(x-offX) / scale
			if sxF < 0 || sxF >= float64(srcW) {
				continue
			}
			sx := b.Min.X + int(sxF)
			dst.SetGray(x, y, paperGray(img.At(sx, sy)))
		}
	}

	var out bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&out, dst); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
