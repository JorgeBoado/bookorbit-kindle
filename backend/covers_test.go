package main

import (
	"bytes"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestRepairCorruptCoverAndDeduplicate(t *testing.T) {
	raw := tinyCover(t)
	var calls atomic.Int32
	s := fakeSyncServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if strings.HasSuffix(r.URL.Path, "/thumbnail") {
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write([]byte("<html>login</html>"))
			return
		}
		w.Write(raw)
	})
	cfg := s.cfg.Get()
	path := s.state.CoverFilePath(cfg.progressScope(), 8)
	if err := s.state.SaveCover(cfg.progressScope(), 8, []byte("old error")); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := httptest.NewRecorder()
			s.handleCover(w, httptest.NewRequest("GET", "/api/cover/8", nil), 8)
			if w.Code != 200 || w.Header().Get("Content-Type") != "image/jpeg" {
				t.Errorf("status %d", w.Code)
				return
			}
			if _, err := jpeg.Decode(w.Body); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if len(readCachedCover(path)) == 0 || calls.Load() != 2 {
		t.Fatalf("expected one thumbnail and one fallback, got %d calls", calls.Load())
	}
}

func TestInvalidCoverNeverCachedAndScreenFallsBack(t *testing.T) {
	raw := tinyCover(t)
	s := fakeSyncServer(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/9/thumbnail") {
			w.Write(raw)
			return
		}
		w.Write(raw[:len(raw)/2])
	})
	w := httptest.NewRecorder()
	s.handleCover(w, httptest.NewRequest("GET", "/api/cover/8", nil), 8)
	if w.Code != 404 {
		t.Fatalf("invalid cover returned %d", w.Code)
	}
	cfg := s.cfg.Get()
	if _, err := os.Stat(s.state.CoverFilePath(cfg.progressScope(), 8)); !os.IsNotExist(err) {
		t.Fatal("cached invalid data")
	}
	data, err := s.client.fetchCover(cfg, 9, true)
	if err != nil {
		t.Fatal(err)
	}
	size, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil || size.Width != 1080 || size.Height != 1440 {
		t.Fatalf("screen fallback: %+v %v", size, err)
	}
}
