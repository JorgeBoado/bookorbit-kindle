package main

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"sync"
)

var coverPrefetchSem = make(chan struct{}, 3)
var coverInFlightMu sync.Mutex

type coverRequest struct {
	done chan struct{}
	data []byte
}

var coverInFlight = map[string]*coverRequest{}
var coverDecodeMu sync.Mutex

// Bound decoded memory on old Kindles, especially during parallel prefetch.
func decodeCover(raw []byte) (image.Image, error) {
	config, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	if config.Width <= 0 || config.Height <= 0 || config.Width > 16384 || config.Height > 16384 || config.Width > 12000000/config.Height {
		return nil, errors.New("portada demasiado grande para el Kindle")
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	return img, err
}

// RGBA values are premultiplied. Composite transparent pixels over paper white.
func paperGray(c color.Color) color.Gray {
	r, g, b, a := c.RGBA()
	return color.Gray{Y: uint8(((299*r+587*g+114*b)/1000 + 0xffff - a) >> 8)}
}

// Keep only one expanded full-size cover in memory at a time, even while
// a screen of thumbnails is being fetched and the Kindle locks.
func renderCover(raw []byte, full bool) ([]byte, error) {
	coverDecodeMu.Lock()
	defer coverDecodeMu.Unlock()
	if full {
		return renderLockscreenPNG(raw, 1080, 1440)
	}
	img, err := decodeCover(raw)
	if err != nil {
		return nil, err
	}
	b := img.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	dstW, dstH := srcW, srcH
	if dstW > 280 {
		dstW = 280
		dstH = max(1, srcH*dstW/srcW)
	}
	if dstH > 420 {
		dstH = 420
		dstW = max(1, srcW*dstH/srcH)
	}

	dst := image.NewGray(image.Rect(0, 0, dstW, dstH))
	for y := 0; y < dstH; y++ {
		sy := b.Min.Y + y*srcH/dstH
		for x := 0; x < dstW; x++ {
			sx := b.Min.X + x*srcW/dstW
			dst.SetGray(x, y, paperGray(img.At(sx, sy)))
		}
	}

	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 72}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// Old installations could cache arbitrary error pages or truncated downloads.
func readCachedCover(path string) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit || !bytes.HasSuffix(data, []byte{0xff, 0xd9}) {
		return nil
	}
	config, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width <= 0 || config.Height <= 0 || config.Width > 280 || config.Height > 1024 {
		return nil
	}
	return data
}

func (s *StateStore) SaveCover(scope string, bookID int, data []byte) error {
	if scope == "" {
		return nil
	}
	if len(data) == 0 {
		return errors.New("portada vacía")
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	p := s.CoverFilePath(scope, bookID)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// Share the in-flight thumbnail between prefetch, download and the visible
// card. The account is part of the key, including during a token rotation.
func (s *StateStore) thumbnail(client *BookOrbitClient, cfg Config, bookID int) []byte {
	scope := cfg.progressScope()
	if scope == "" {
		return nil
	}
	key := s.CoverFilePath(scope, bookID)
	coverInFlightMu.Lock()
	if pending := coverInFlight[key]; pending != nil {
		coverInFlightMu.Unlock()
		<-pending.done
		return pending.data
	}
	current := &coverRequest{done: make(chan struct{})}
	coverInFlight[key] = current
	coverInFlightMu.Unlock()
	defer func() {
		coverInFlightMu.Lock()
		delete(coverInFlight, key)
		close(current.done)
		coverInFlightMu.Unlock()
	}()
	if data := readCachedCover(key); len(data) > 0 {
		current.data = data
		return data
	}
	coverPrefetchSem <- struct{}{}
	defer func() { <-coverPrefetchSem }()
	if !client.cfgStore.Get().sameAuthSession(cfg) {
		return nil
	}
	data, err := client.fetchCover(cfg, bookID, false)
	if err != nil || !client.cfgStore.Get().sameAuthSession(cfg) {
		return nil
	}
	_ = s.SaveCover(scope, bookID, data)
	current.data = data
	return data
}

func PrefetchCovers(client *BookOrbitClient, state *StateStore, cfg Config, books []EnrichedBook) {
	if cfg.progressScope() == "" {
		return
	}
	seen := map[int]bool{}
	for _, b := range books {
		if !b.HasCover || b.ID <= 0 || b.LocalOnly || seen[b.ID] {
			continue
		}
		seen[b.ID] = true
		go state.thumbnail(client, cfg, b.ID)
	}
}
