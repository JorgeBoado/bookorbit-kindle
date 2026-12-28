package main

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"os"
	"path/filepath"
	"sync"
)

var coverPrefetchSem = make(chan struct{}, 3)
var coverInFlightMu sync.Mutex
var coverInFlight = map[string]bool{}

// Bound decoded memory on old Kindles, especially during parallel prefetch.
func decodeCover(raw []byte) (image.Image, error) {
	config, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	if config.Width <= 0 || config.Height <= 0 || config.Width > 12000000/config.Height {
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

// OptimizeCoverForEInk converts compatible covers to small grayscale JPEGs.
func OptimizeCoverForEInk(raw []byte) []byte {
	img, err := decodeCover(raw)
	if err != nil {
		return raw
	}
	b := img.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if srcW <= 0 || srcH <= 0 {
		return raw
	}

	dstW, dstH := srcW, srcH
	const maxW = 280
	if srcW > maxW {
		dstW = maxW
		dstH = srcH * maxW / srcW
		if dstH < 1 {
			dstH = 1
		}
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
		return raw
	}
	return out.Bytes()
}

func (s *StateStore) SaveCover(scope string, bookID int, data []byte) error {
	if scope == "" {
		return nil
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

func PrefetchCovers(client *BookOrbitClient, state *StateStore, cfg Config, books []EnrichedBook) {
	scope := cfg.progressScope()
	if scope == "" {
		return
	}
	for _, b := range books {
		if !b.HasCover || b.ID <= 0 || b.LocalOnly {
			continue
		}
		if _, err := os.Stat(state.CoverFilePath(scope, b.ID)); err == nil {
			continue
		}
		bookID := b.ID
		key := state.CoverFilePath(scope, b.ID)
		coverInFlightMu.Lock()
		if coverInFlight[key] {
			coverInFlightMu.Unlock()
			continue
		}
		coverInFlight[key] = true
		coverInFlightMu.Unlock()

		go func(id int) {
			coverPrefetchSem <- struct{}{}
			defer func() {
				<-coverPrefetchSem
				coverInFlightMu.Lock()
				delete(coverInFlight, key)
				coverInFlightMu.Unlock()
			}()
			if _, err := os.Stat(state.CoverFilePath(scope, id)); err == nil {
				return
			}
			if !client.cfgStore.Get().sameAuthSession(cfg) {
				return
			}
			if raw, _, err := client.FetchCoverBytes(cfg, id); err == nil && len(raw) > 0 {
				_ = state.SaveCover(scope, id, OptimizeCoverForEInk(raw))
			}
		}(bookID)
	}
}
