package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestFailedDownloadRegistration(t *testing.T) {
	s := NewStateStore(t.TempDir(), t.TempDir())
	// A directory at the JSON path makes the final rename fail.
	if err := os.Mkdir(s.statePath, 0755); err != nil {
		t.Fatal(err)
	}
	if err := s.PutLocalBook(&LocalBook{FileID: 1}); err == nil {
		t.Fatal("expected write error")
	}
	if _, ok := s.GetLocalBook(1); ok {
		t.Fatal("failed download reported as available")
	}
}

func TestDeletedDownloadStatus(t *testing.T) {
	s := NewStateStore(t.TempDir(), t.TempDir())
	s.SetDownloadStatus(&DownloadStatus{FileID: 1, Percent: 100})
	if err := s.PutLocalBook(&LocalBook{FileID: 1, FilePath: s.BookFilePath(1, 1, "pdf")}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteLocalBook(1); err != nil {
		t.Fatal(err)
	}
	if _, st := s.downloadSnapshot(1); st != nil {
		t.Fatal("deleted download still reports done")
	}
}

func TestRejectFalseDownloads(t *testing.T) {
	for name, body := range map[string]string{"empty.pdf": "", "login.pdf": "<!doctype html><title>Login</title>", "broken.epub": "PK", "login.epub": "sign in"} {
		t.Run(name, func(t *testing.T) {
			s := fakeSyncServer(t, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, body) })
			path := filepath.Join(s.state.booksDir, name)
			if err := os.WriteFile(path, []byte("existing"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := s.client.DownloadFile(s.cfg.Get(), 12, path, nil); err == nil {
				t.Error("accepted a non-book response")
			}
			b, err := os.ReadFile(path)
			if err != nil || string(b) != "existing" {
				t.Error("replaced existing book")
			}
			if _, err := os.Stat(path + ".part"); !os.IsNotExist(err) {
				t.Error("left partial file")
			}
		})
	}
}

func TestDeleteDoesNotLoseBookOnStorageFailure(t *testing.T) {
	s := NewStateStore(t.TempDir(), t.TempDir())
	file := s.BookFilePath(1, 2, "pdf")
	if err := os.WriteFile(file, []byte("book"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.PutLocalBook(&LocalBook{BookID: 1, FileID: 2, Format: "pdf", FilePath: file}); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(s.statePath+".tmp", 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteLocalBook(2); err == nil {
		t.Fatal("did not report disk failure")
	}
	if _, err := os.Stat(file); err != nil {
		t.Error("removed the book despite failure")
	}
	if _, ok := s.GetLocalBook(2); !ok {
		t.Error("discarded book registration")
	}
}

func TestProgressMustStillMatchDownload(t *testing.T) {
	s := NewStateStore(t.TempDir(), t.TempDir())
	if err := s.PutLocalBook(&LocalBook{BookID: 2, FileID: 42, Format: "epub", ProgressScope: "new"}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []LocalProgress{{BookID: 1, FileID: 42, Format: "pdf"}, {BookID: 2, FileID: 41, Format: "epub"}, {BookID: 2, FileID: 42, Format: "epub", ProgressScope: "old"}} {
		if err := s.SaveBookProgress(&p); err == nil {
			t.Error("accepted a stale page turn")
		}
	}
}

func TestDamagedStoresArePreserved(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"config.json", "state.json"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{broken"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cs := NewConfigStore(dir)
	st := NewStateStore(dir, t.TempDir())
	if err := cs.UpdateReader(ReaderPrefs{}); err == nil {
		t.Error("overwrote unreadable settings")
	}
	if err := st.PutLocalBook(&LocalBook{FileID: 1}); err == nil {
		t.Error("overwrote unreadable state")
	}
	for _, name := range []string{"config.json", "state.json"} {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(data) != "{broken" {
			t.Error("lost recovery data")
		}
	}
}

func TestDownloadRegisterAndDelete(t *testing.T) {
	var count atomic.Int32
	s := fakeSyncServer(t, func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		if r.URL.Path != "/api/v1/books/files/15/download" {
			t.Error(r.URL.Path)
		}
		io.WriteString(w, "%PDF-1.6\nexample\n%%EOF")
	})
	scope := s.cfg.Get().progressScope()
	body := `{"format":"pdf","fileId":15,"bookId":7,"scope":"` + scope + `"}`
	start := func() int { return requestJSON(s.handleDownloadStart, "POST", "/api/download", body).Code }
	if start() != 202 {
		t.Fatal("did not start")
	}
	if status := start(); status != 202 && status != 200 {
		t.Fatal(status)
	}
	for i := 0; i < 200; i++ {
		w := httptest.NewRecorder()
		s.handleDownloadStatus(w, httptest.NewRequest("GET", "/api/download/15/status", nil), 15)
		if strings.Contains(w.Body.String(), `"done":true`) {
			break
		}
		if !strings.Contains(w.Body.String(), `"active":true`) {
			t.Fatal(w.Body)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if start() != 200 || count.Load() != 1 {
		t.Fatal("download was duplicated or not persisted")
	}
	for _, q := range []string{"wrong", scope} {
		w := requestJSON(s.handleLocalBookRoutes, "DELETE", "/api/local/15?bookId=7&scope="+q, "")
		_, ok := s.state.GetLocalBook(15)
		if q != scope && (w.Code != 409 || !ok) || q == scope && (w.Code != 200 || ok) {
			t.Fatal(w.Body)
		}
	}
}
