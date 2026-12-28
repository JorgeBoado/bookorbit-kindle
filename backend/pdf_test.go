package main

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newFakePdfManager(t *testing.T, blockedPage, blockInfo string) (*PdfManager, string, []byte) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "fixture.pdf")
	var pngBytes bytes.Buffer
	img := image.NewGray(image.Rect(0, 0, 8, 8))
	img.SetGray(0, 0, color.Gray{Y: 255})
	if err := png.Encode(&pngBytes, img); err != nil {
		t.Fatal(err)
	}
	pngPath := filepath.Join(root, "fixture.png")
	if err := os.WriteFile(pngPath, pngBytes.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(root, "requests")
	t.Setenv("PDF_TEST_BLOCKED_PAGE", blockedPage)
	t.Setenv("PDF_TEST_BLOCK_INFO", blockInfo)
	t.Setenv("PDF_TEST_LOG", logPath)
	t.Setenv("PDF_TEST_PNG", pngPath)
	fake := `#!/bin/sh
set -eu
case "$1" in
	info)
		if [ "$PDF_TEST_BLOCK_INFO" = "yes" ]; then exec sleep 15; fi
		echo "Pages: 6";;
	show)
		echo '"Chapter one" #page=1';;
	draw)
		output=
		while [ "$#" -gt 1 ]; do
			if [ "$1" = "-o" ]; then output=$2; shift; fi
			shift
		done
		printf '%s\n' "$1" >> "$PDF_TEST_LOG"
		if [ "$1" = "$PDF_TEST_BLOCKED_PAGE" ]; then exec sleep 15; fi
		cp "$PDF_TEST_PNG" "$output";;
	*) exit 7;;
esac
`
	if err := os.WriteFile(filepath.Join(root, "mutool"), []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	pm := NewPdfManager(root, root)
	t.Cleanup(func() {
		pm.beginVisibleRender()
		waitPdf(t, 3*time.Second, func() bool {
			pm.scheduleMu.Lock()
			defer pm.scheduleMu.Unlock()
			return !pm.prefetchRunning
		})
	})
	return pm, path, pngBytes.Bytes()
}

func waitPdf(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("no se alcanzó el estado esperado")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPdfVisibleRenderCancelsPrefetch(t *testing.T) {
	pm, path, expected := newFakePdfManager(t, "2", "")
	stateDir := t.TempDir()
	state := NewStateStore(stateDir, t.TempDir())
	if err := state.PutLocalBook(&LocalBook{BookID: 8, FileID: 42, Format: "pdf", FilePath: path}); err != nil {
		t.Fatal(err)
	}
	server := &Server{pdf: pm, state: state, cfg: NewConfigStore(stateDir)}
	request := func(ctx context.Context, route string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		server.handleLocalBookRoutes(rec, httptest.NewRequest(http.MethodGet, route, nil).WithContext(ctx))
		return rec
	}
	rec := request(context.Background(), "/api/local/42/pdf/meta")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"pageCount":6`) {
		t.Fatalf("metadatos inesperados: %d %s", rec.Code, rec.Body.String())
	}
	rec = request(context.Background(), "/api/local/42/pdf/page/1?dpi=150&crop=0")
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), expected) || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("respuesta inesperada para página visible 1: %d", rec.Code)
	}
	waitPdf(t, 3*time.Second, func() bool {
		b, _ := os.ReadFile(os.Getenv("PDF_TEST_LOG"))
		return strings.Contains(string(b), "2\n")
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rec = request(ctx, "/api/local/42/pdf/page/4?dpi=150&crop=0")
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), expected) {
		t.Fatalf("la precarga de la página 2 no debe bloquear la página 4: %d %q", rec.Code, rec.Body.String())
	}
	waitPdf(t, 3*time.Second, func() bool {
		pm.scheduleMu.Lock()
		defer pm.scheduleMu.Unlock()
		return !pm.prefetchRunning
	})
	if _, err := os.Stat(pm.pageCachePath(42, 2, 150, false)); !os.IsNotExist(err) {
		t.Fatalf("precarga cancelada no debe publicarse: %v", err)
	}
	for _, page := range []int{4, 5, 3} {
		if _, err := os.Stat(pm.pageCachePath(42, page, 150, false)); err != nil {
			t.Fatalf("faltó la página %d: %v", page, err)
		}
	}
	log, err := os.ReadFile(os.Getenv("PDF_TEST_LOG"))
	if err != nil || string(log) != "1\n2\n4\n5\n3\n" {
		t.Fatalf("orden de renderizado inesperado: %q, %v", log, err)
	}
}

func TestPdfDrawDeadlineAndSlotReuse(t *testing.T) {
	pm, path, expected := newFakePdfManager(t, "1", "")
	pm.commandTimeout = 100 * time.Millisecond
	if _, err := pm.RenderPage(12, path, 1, 150, false); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("se esperaba un timeout explícito: %v", err)
	}
	if _, err := os.Stat(pm.pageCachePath(12, 1, 150, false) + ".raw.png"); !os.IsNotExist(err) {
		t.Fatalf("el render fallido dejó un archivo parcial: %v", err)
	}
	pm.commandTimeout = time.Second
	if b, err := pm.RenderPage(12, path, 2, 150, false); err != nil || !bytes.Equal(b, expected) {
		t.Fatalf("el tiempo de espera no debe bloquear el siguiente render: %v", err)
	}
}

func TestPdfMetadataDeadline(t *testing.T) {
	pm, path, _ := newFakePdfManager(t, "", "yes")
	pm.commandTimeout = 100 * time.Millisecond
	if _, err := pm.GetMeta(12, path); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("se esperaba un timeout explícito en metadatos: %v", err)
	}
}

func TestPdfCanceledVisibleRequestDoesNotStartDraw(t *testing.T) {
	pm, path, _ := newFakePdfManager(t, "", "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := pm.renderPageContext(ctx, 12, path, 1, 150, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("se esperaba cancelación: %v", err)
	}
	if _, err := os.Stat(os.Getenv("PDF_TEST_LOG")); !os.IsNotExist(err) {
		t.Fatalf("no debería haberse ejecutado mutool: %v", err)
	}
}

func TestPDFOutlineWithMuPDFMarkers(t *testing.T) {
	raw := "-\t\"Parte una\"\t#page=1&view=Fit\n|\t\t\"Anexo \\\"A\\\"\"\t#page=2&zoom=100\n+\t\"Fin\" #page=3\r\n\"Classic\" #page=2\n|\t\"Absent\" #page=8\n|\t\"External\" https://example.test\n"
	toc := parsePDFOutline(raw, 3)
	if len(toc) != 4 || toc[0].Level != 0 || toc[1].Title != `Anexo "A"` || toc[1].Level != 1 || toc[2].Page != 3 || toc[3].Title != "Classic" {
		t.Fatalf("outline=%+v", toc)
	}
}

func TestPdfRetireCancelsPendingAndEvictsOnlyOneBook(t *testing.T) {
	pm, path, _ := newFakePdfManager(t, "2", "")
	if _, err := pm.GetMeta(42, path); err != nil {
		t.Fatal(err)
	}
	if _, err := pm.GetMeta(47, path); err != nil {
		t.Fatal(err)
	}
	if _, err := pm.RenderPage(42, path, 1, 150, false); err != nil {
		t.Fatal(err)
	}
	waitPdf(t, 2*time.Second, func() bool {
		r, _ := os.ReadFile(os.Getenv("PDF_TEST_LOG"))
		return strings.Contains(string(r), "2\n")
	})
	if err := pm.clearCache(42); err != nil {
		t.Fatal(err)
	}
	if pm.metaCache[42] != nil || pm.metaCache[47] == nil {
		t.Fatal("wrong file metadata evicted")
	}
	if _, err := os.Stat(pm.pageCachePath(42, 1, 150, false)); !os.IsNotExist(err) {
		t.Fatal("old page still present", err)
	}
	if err := pm.clearCache(0); err != nil || len(pm.metaCache) > 0 {
		t.Fatal("clear failed", err)
	}
}

func TestPDFCorruptCachedPageRegenerated(t *testing.T) {
	pm, file, expected := newFakePdfManager(t, "", "")
	cached := pm.pageCachePath(42, 1, 150, false)
	if err := os.MkdirAll(filepath.Dir(cached), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cached, expected[:len(expected)-12], 0600); err != nil {
		t.Fatal(err)
	}
	data, err := pm.RenderPage(42, file, 1, 150, false)
	if err != nil || !bytes.Equal(data, expected) {
		t.Fatalf("invalid page from interrupted cache: %v", err)
	}
	if err := os.WriteFile(os.Getenv("PDF_TEST_PNG"), []byte("truncated"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := pm.RenderPage(42, file, 2, 150, false); err == nil {
		t.Fatal("corrupt output reported as successful")
	}
	if _, err := os.Stat(pm.pageCachePath(42, 2, 150, false)); !os.IsNotExist(err) {
		t.Fatal("corrupt output cached")
	}
}

func TestPDFCropAndClearOnlyRenderCache(t *testing.T) {
	img := image.NewGray(image.Rect(0, 0, 320, 480))
	for i := range img.Pix {
		img.Pix[i] = 255
	}
	for y := 100; y < 410; y++ {
		for x := 50; x < 270; x++ {
			img.SetGray(x, y, color.Gray{Y: 0})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	cropped, err := autoCropGrayscalePNG(buf.Bytes())
	if err != nil || !validPDFPage(cropped) {
		t.Fatalf("crop invalid: %v", err)
	}
	bounds, err := png.DecodeConfig(bytes.NewReader(cropped))
	if err != nil || bounds.Width < 220 || bounds.Height < 310 || bounds.Width >= 320 || bounds.Height >= 480 {
		t.Fatalf("crop bounds %+v %v", bounds, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := autoCropGrayscalePNGContext(ctx, buf.Bytes()); !errors.Is(err, context.Canceled) {
		t.Fatalf("did not cancel: %v", err)
	}
	for _, hasPDF := range []bool{false, true} {
		dir, cache := t.TempDir(), t.TempDir()
		s := &Server{state: NewStateStore(dir, cache)}
		if hasPDF {
			s.pdf = NewPdfManager(cache, "")
		}
		if err := os.MkdirAll(filepath.Join(cache, "pdf"), 0700); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(cache, "other")
		for _, name := range []string{marker, filepath.Join(cache, "pdf", "render.png")} {
			if err := os.WriteFile(name, cropped, 0600); err != nil {
				t.Fatal(err)
			}
		}
		w := requestJSON(s.handleClearCache, "POST", "/api/cache/clear", "")
		if w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		if _, err := os.Stat(filepath.Join(cache, "pdf")); !os.IsNotExist(err) {
			t.Error("render cache was not cleared")
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatal("unrelated cache entry removed")
		}
	}
}
