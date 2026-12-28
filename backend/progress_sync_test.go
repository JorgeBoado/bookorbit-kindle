package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func fakeSyncServer(t *testing.T, handler http.HandlerFunc) *Server {
	t.Helper()
	host := httptest.NewServer(handler)
	t.Cleanup(host.Close)
	dir := t.TempDir()
	cfg := NewConfigStore(dir)
	c := cfg.Get()
	c.ServerURL = host.URL
	c.AuthMode = "apikey"
	c.APIKey = "bok_test"
	c.verifyProgressOwner(1)
	if err := cfg.Save(c); err != nil {
		t.Fatal(err)
	}
	state := NewStateStore(dir, t.TempDir())
	if err := state.PutLocalBook(&LocalBook{FileID: 11, ProgressScope: c.progressScope()}); err != nil {
		t.Fatal(err)
	}
	return &Server{cfg: cfg, state: state, client: NewBookOrbitClient(cfg)}
}

func saveTestPage(s *Server, page int, target string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	b, _ := json.Marshal(LocalProgress{BookID: 1, FileID: 11, Format: "pdf", Page: page})
	s.handleSaveProgress(w, httptest.NewRequest(http.MethodPost, target, bytes.NewReader(b)))
	return w
}

func TestSlowAcknowledgementDoesNotClearNewerPage(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{}, 1)
	s := fakeSyncServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var write ReadingProgressWriteReq
		if err := json.Unmarshal(body, &write); err != nil || len(write.Writes) != 1 || write.Writes[0].Text == nil || *write.Writes[0].Text.Page != 2 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		close(entered)
		select {
		case <-release:
			io.WriteString(w, `{"results":[{"fileId":11,"status":"saved"}]}`)
		case <-r.Context().Done():
		}
	})
	defer close(release)
	finished := make(chan *httptest.ResponseRecorder, 1)
	go func() { finished <- saveTestPage(s, 2, "/api/sync/progress") }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("first progress did not reach test server")
	}
	if w := saveTestPage(s, 3, "/api/sync/progress?sync=0"); w.Code != http.StatusOK {
		t.Fatalf("local save failed: %s", w.Body)
	}
	// Release the response before the local assertion without double-closing.
	release <- struct{}{}
	select {
	case w := <-finished:
		var res struct{ SyncedRemote bool }
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || res.SyncedRemote {
			t.Fatalf("stale response falsely confirmed new progress: %s", w.Body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first save did not return")
	}
	if p, _ := s.state.GetProgress(11); p == nil || p.Page != 3 || !p.Dirty {
		t.Fatalf("new page did not remain pending: %+v", p)
	}
}

func TestProgressAcknowledgementMustBeExplicit(t *testing.T) {
	for name, payload := range map[string]string{
		"missing":        `{"results":[]}`,
		"unknown status": `{"results":[{"fileId":11,"status":"invalid"}]}`,
		"wrong file":     `{"results":[{"fileId":22,"status":"saved"}]}`,
		"duplicate":      `{"results":[{"fileId":11,"status":"saved"},{"fileId":11,"status":"saved"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			s := fakeSyncServer(t, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, payload) })
			w := saveTestPage(s, 2, "/api/sync/progress")
			if p, _ := s.state.GetProgress(11); p == nil || !p.Dirty || !bytes.Contains(w.Body.Bytes(), []byte(`"syncedRemote":false`)) {
				t.Fatalf("unconfirmed write reported as saved: progress=%+v body=%s", p, w.Body)
			}
			if n, err := s.flushDirtyProgress(); n != 0 || err == nil {
				t.Fatalf("batch should preserve pending state, count=%d err=%v", n, err)
			}
		})
	}
}

func TestOldRemoteConflictCannotReplaceNewerProgress(t *testing.T) {
	s := &Server{state: NewStateStore(t.TempDir(), t.TempDir())}
	if err := s.state.PutLocalBook(&LocalBook{FileID: 11}); err != nil {
		t.Fatal(err)
	}
	sent := &LocalProgress{FileID: 11, Page: 2, Dirty: true}
	current := &LocalProgress{FileID: 11, Page: 3, Dirty: true}
	for _, p := range []*LocalProgress{sent, current} {
		if err := s.state.SaveProgress(p); err != nil {
			t.Fatal(err)
		}
	}
	remotePage := 8
	result := ReadingProgressWriteResult{FileID: 11, Status: "superseded", Progress: ReadingProgressEntry{
		FileID: 11, Text: ReadingTextPos{Page: &remotePage},
	}}
	if ok, err := s.applyProgressResult(sent, result); ok || err != nil {
		t.Fatalf("stale conflict applied: %v %v", ok, err)
	}
	if p, _ := s.state.GetProgress(11); *p != *current {
		t.Fatalf("stale conflict changed new row: %+v", p)
	}
	if ok, err := s.applyProgressResult(current, result); !ok || err != nil {
		t.Fatalf("current conflict not applied: %v %v", ok, err)
	}
	if p, _ := s.state.GetProgress(11); p.Page != remotePage || p.Dirty {
		t.Fatalf("current conflict should reconcile to the server position: %+v", p)
	}
}

func TestScopeDoesNotUploadUnownedOrOtherAccountProgress(t *testing.T) {
	requests := 0
	s := fakeSyncServer(t, func(w http.ResponseWriter, _ *http.Request) {
		requests++
		io.WriteString(w, `{"results":[{"fileId":11,"status":"saved"}]}`)
	})
	firstScope := s.cfg.Get().progressScope()
	if w := saveTestPage(s, 7, "/api/sync/progress?sync=0"); w.Code != http.StatusOK {
		t.Fatal(w.Body.String())
	}
	if err := s.state.SaveProgress(&LocalProgress{FileID: 11, Page: 2, Dirty: true}); err != nil {
		t.Fatal(err)
	}
	firstCfg := s.cfg.Get()
	if _, err := s.cfg.Mutate(func(c *Config) bool {
		c.clearAuth()
		c.AuthMode = "apikey"
		c.APIKey = "bok_other_test"
		c.verifyProgressOwner(2)
		return true
	}); err != nil {
		t.Fatal(err)
	}

	w := saveTestPage(s, 8, "/api/sync/progress")
	if !bytes.Contains(w.Body.Bytes(), []byte(`"localOnly":true`)) {
		t.Fatalf("expected offline-only status on the other account: %s", w.Body)
	}
	if n, err := s.flushDirtyProgress(); err != nil || n != 0 || requests != 0 {
		t.Fatalf("a pending record escaped its account, count=%d calls=%d err=%v", n, requests, err)
	}
	if p, _ := s.state.GetScopedProgress(firstScope, 11); p == nil || !p.Dirty || p.Page != 8 {
		t.Fatalf("original account's pending page was lost: %+v", p)
	}
	if p, _ := s.state.GetScopedProgress("", 11); p == nil || !p.Dirty || p.Page != 2 {
		t.Fatalf("legacy local-only page was lost: %+v", p)
	}
	if err := s.cfg.Save(firstCfg); err != nil {
		t.Fatal(err)
	}
	if n, err := s.flushDirtyProgress(); err != nil || n != 1 || requests != 1 {
		t.Fatalf("verified account could not flush its own page, count=%d calls=%d err=%v", n, requests, err)
	}
}

func TestScopeBoundToVerifiedServerAndCredentials(t *testing.T) {
	c := Config{ServerURL: "https://library-one.example", AuthMode: "apikey", APIKey: "bok_test"}
	if c.progressScope() != "" {
		t.Fatal("unverified account unexpectedly has a scope")
	}
	c.verifyProgressOwner(5)
	scope := c.progressScope()
	if scope == "" {
		t.Fatal("verified account lacks a scope")
	}
	c.ServerURL = "https://library-two.example"
	if c.progressScope() != "" {
		t.Fatal("manually edited server URL retained an account's binding")
	}
	c.verifyProgressOwner(5)
	if c.progressScope() == scope || c.progressScope() == "" {
		t.Fatal("same user ID on a different server reused the original scope")
	}
	c.APIKey = "bok_new"
	if c.progressScope() != "" {
		t.Fatal("manually edited credentials retained an account's binding")
	}
}

func TestLegacyLinkRequiresFullFileMatchAndRetainsOriginal(t *testing.T) {
	for name, edition := range map[string]string{"identical": "Book bytes A", "different": "Book bytes B"} {
		t.Run(name, func(t *testing.T) {
			puts := 0
			s := fakeSyncServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut {
					puts++
				}
				if r.URL.Path != "/api/v1/books/files/11/download" ||
					r.Header.Get("X-Api-Key") != "bok_test" {
					w.WriteHeader(404)
					return
				}
				io.WriteString(w, edition)
			})
			file := filepath.Join(t.TempDir(), "book.epub")
			if err := os.WriteFile(file, []byte("Book bytes A"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := s.state.PutLocalBook(&LocalBook{BookID: 1, FileID: 11, FilePath: file, Format: "epub"}); err != nil {
				t.Fatal(err)
			}
			if err := s.state.SaveProgress(&LocalProgress{FileID: 11, CFI: "saved local position", Dirty: true, UpdatedAt: "2026-12-01T10:00:00Z"}); err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			s.handleLocalBookRoutes(w, httptest.NewRequest(http.MethodPost, "/api/local/11/adopt-progress", nil))
			legacy, _ := s.state.GetScopedProgress("", 11)
			if legacy == nil || legacy.CFI != "saved local position" || puts != 0 {
				t.Fatalf("linking discarded or sent the legacy position: old=%+v writes=%d", legacy, puts)
			}
			book, _ := s.state.GetLocalBook(11)
			scope := s.cfg.Get().progressScope()
			if name == "identical" {
				next, _ := s.state.GetScopedProgress(scope, 11)
				if w.Code != 200 || book.ProgressScope != scope || next == nil || !next.Dirty || next.CFI != legacy.CFI || next.UpdatedAt != legacy.UpdatedAt {
					t.Fatalf("matching book not linked: %d %s %+v", w.Code, w.Body, next)
				}
			} else if w.Code != 409 || book.ProgressScope != "" || len(s.state.DirtyProgressList(scope)) != 0 {
				t.Fatalf("differing edition linked: %d %s %+v", w.Code, w.Body, book)
			}
		})
	}
}

func TestFlushAllBatchesAndKeepNewRevisions(t *testing.T) {
	var batches []int
	var s *Server
	s = fakeSyncServer(t, func(w http.ResponseWriter, r *http.Request) {
		var req ReadingProgressWriteReq
		if r.Method != "PUT" || json.NewDecoder(r.Body).Decode(&req) != nil {
			w.WriteHeader(400)
			return
		}
		batches = append(batches, len(req.Writes))
		if len(batches) == 1 {
			// A page turn while batch one is in flight must supersede the queued snapshot.
			if err := s.state.SaveProgress(&LocalProgress{FileID: 52, ProgressScope: s.cfg.Get().progressScope(), Page: 30, Dirty: true}); err != nil {
				t.Error(err)
			}
		}
		var resp ReadingProgressWriteResp
		for _, write := range req.Writes {
			if write.FileID == 52 {
				t.Error("flushed an obsolete revision")
			}
			resp.Results = append(resp.Results, ReadingProgressWriteResult{FileID: write.FileID, Status: "saved"})
		}
		json.NewEncoder(w).Encode(resp)
	})
	scope := s.cfg.Get().progressScope()
	for i := 1; i <= 53; i++ {
		if err := s.state.SaveProgress(&LocalProgress{FileID: i, ProgressScope: scope, Page: 2, Dirty: true}); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.flushDirtyProgress()
	if err != nil || n != 52 || len(batches) != 3 || batches[0] != 25 || batches[1] != 25 || batches[2] != 2 {
		t.Fatalf("synced %d batches %v err %v", n, batches, err)
	}
	if pending := s.state.DirtyProgressList(scope); len(pending) != 1 || pending[0].Page != 30 {
		t.Fatal("lost the concurrent turn")
	}
}

func TestIncompleteConflictKeepsPendingPage(t *testing.T) {
	for _, payload := range []string{
		`{"results":[{"fileId":11,"status":"superseded"}]}`,
		`{"results":[{"fileId":11,"status":"superseded","progress":{"fileId":12,"text":{"page":8}}}]}`,
	} {
		s := fakeSyncServer(t, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, payload) })
		w := saveTestPage(s, 7, "/api/sync/progress")
		p, _ := s.state.GetProgress(11)
		if !p.Dirty || p.Page != 7 || !bytes.Contains(w.Body.Bytes(), []byte("syncError")) {
			t.Fatal("incomplete conflict erased the saved page")
		}
	}
}

func TestSyncUsesTextTimestampAndFileID(t *testing.T) {
	for _, tc := range []struct {
		name, stamp string
		id, want    int
	}{
		{"new text one second later", "2026-12-01T10:00:01Z", 11, 8},
		{"new narration only", "2026-12-01T09:00:00Z", 11, 7},
		{"different file", "2026-12-01T11:00:00Z", 22, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fakeSyncServer(t, func(w http.ResponseWriter, r *http.Request) {
				now := "2026-12-01T11:00:00Z"
				page := 8
				json.NewEncoder(w).Encode(ReadingProgressListResp{Items: []ReadingProgressEntry{{FileID: tc.id, UpdatedAt: &now, Text: ReadingTextPos{Page: &page, UpdatedAt: &tc.stamp}}}})
			})
			if err := s.state.SaveBookProgress(&LocalProgress{FileID: 11, Page: 7, UpdatedAt: "2026-12-01T10:00:00Z"}); err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			s.handleSyncBook(w, httptest.NewRequest("GET", "/api/sync/book/11", nil), 11)
			p, _ := s.state.GetProgress(11)
			if p.Page != tc.want || tc.want == 8 && p.UpdatedAt != tc.stamp {
				t.Fatalf("unexpected position %+v", p)
			}
		})
	}
}

func TestSupersededAfterRemovingCopy(t *testing.T) {
	s := fakeSyncServer(t, func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"results":[{"fileId":11,"status":"superseded","progress":{"fileId":11,"percentage":75,"text":{"cfi":"epubcfi(/6/8[end]!/4/2/1:2)"}}}]}`)
	})
	s.epub = NewEpubManager()
	defer s.epub.Evict(11)
	scope := s.cfg.Get().progressScope()
	lb := &LocalBook{FileID: 11, BookID: 1, Format: "epub", FilePath: writeTestEPUB(t, exampleRefs), ProgressScope: scope}
	if err := s.state.PutLocalBook(lb); err != nil {
		t.Fatal(err)
	}
	if err := s.state.SaveBookProgress(&LocalProgress{FileID: 11, BookID: 1, Percentage: 10, Dirty: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.state.DeleteLocalBook(11); err != nil {
		t.Fatal(err)
	}
	if n, err := s.flushDirtyProgress(); err != nil || n != 1 {
		t.Fatalf("sync %d %v", n, err)
	}
	if _, ok := s.state.GetLocalBook(11); ok {
		t.Fatal("resurrected removed book")
	}
	p, ok := s.state.GetScopedProgress(scope, 11)
	if !ok || p.Dirty || p.Percentage != 75 || !p.ResolveEPUB {
		t.Fatalf("pending after confirmed response: %+v", p)
	}
	// Recover the actual chapter when the file becomes available again.
	lb.FilePath = writeTestEPUB(t, exampleRefs)
	if err := s.state.PutLocalBook(lb); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.handleLocalBookRoutes(w, httptest.NewRequest("GET", "/api/local/11/epub/meta", nil))
	var data struct{ Progress LocalProgress }
	if json.Unmarshal(w.Body.Bytes(), &data) != nil || data.Progress.ChapterIndex != 1 || data.Progress.ChapterFrac != 0.5 || data.Progress.ResolveEPUB {
		t.Fatalf("wrong restored position: %s", w.Body.String())
	}
}

func TestPartialRejectionDoesNotBlockLaterBatches(t *testing.T) {
	s := fakeSyncServer(t, func(w http.ResponseWriter, r *http.Request) {
		var batch ReadingProgressWriteReq
		if err := json.NewDecoder(r.Body).Decode(&batch); err != nil {
			t.Error(err)
			return
		}
		resp := ReadingProgressWriteResp{}
		for _, write := range batch.Writes {
			status := "rejected"
			if write.FileID > 25 {
				status = "saved"
			}
			resp.Results = append(resp.Results, ReadingProgressWriteResult{FileID: write.FileID, Status: status})
		}
		json.NewEncoder(w).Encode(resp)
	})
	scope := s.cfg.Get().progressScope()
	for i := 1; i <= 27; i++ {
		if err := s.state.SaveProgress(&LocalProgress{ProgressScope: scope, FileID: i, Dirty: true, Page: 2}); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.flushDirtyProgress()
	if err == nil || n != 2 || len(s.state.DirtyProgressList(scope)) != 25 {
		t.Fatalf("synced %d, err %v", n, err)
	}
}

func TestInvalidPositionsDoNotOverwriteReading(t *testing.T) {
	s := fakeSyncServer(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) })
	saveTestPage(s, 7, "/api/sync/progress?sync=0")
	before, _ := s.state.GetProgress(11)
	for _, change := range []func(*LocalProgress){
		func(p *LocalProgress) { p.Percentage = 100.1 },
		func(p *LocalProgress) { p.ChapterFrac = -0.1 },
		func(p *LocalProgress) { p.Page = 0 },
		func(p *LocalProgress) { p.TotalPages = 6 },
	} {
		p := *before
		change(&p)
		body, _ := json.Marshal(p)
		w := httptest.NewRecorder()
		s.handleSaveProgress(w, httptest.NewRequest("POST", "/api/sync/progress?sync=0", bytes.NewReader(body)))
		if w.Code != 400 {
			t.Fatalf("accepted invalid position: %s", body)
		}
	}
	for _, page := range []int{-3, 200} {
		entry := ReadingProgressEntry{FileID: 11, Percentage: 16, Text: ReadingTextPos{Page: &page}}
		if entry.hasPosition("pdf", 100) {
			t.Fatalf("invalid server page %d", page)
		}
	}
	if after, _ := s.state.GetProgress(11); *after != *before {
		t.Fatalf("position was changed: %+v", after)
	}
}
