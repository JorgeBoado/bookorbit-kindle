package main

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func requestJSON(handler http.HandlerFunc, method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	handler(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	return w
}

func TestAccountChangeIsTransactional(t *testing.T) {
	for _, mode := range []string{"apikey", "password"} {
		for _, status := range []int{200, 401, 503, 204} {
			t.Run(fmt.Sprintf("%s/%d", mode, status), func(t *testing.T) {
				var s *Server
				s = fakeSyncServer(t, func(w http.ResponseWriter, r *http.Request) {
					if s.cfg.Get().APIKey != "bok_test" {
						t.Error("account changed before verification")
					}
					switch r.URL.Path {
					case "/api/v1/auth/login":
						var req map[string]string
						if json.NewDecoder(r.Body).Decode(&req) != nil || req["clientKind"] != "native" || req["username"] != "other" {
							t.Error("incorrect login")
						}
						fmt.Fprint(w, `{"accessToken":"new-token","refreshToken":"new-refresh"}`)
					case "/api/v1/auth/me":
						if mode == "apikey" && r.Header.Get("X-Api-Key") != "bok_new" || mode == "password" && r.Header.Get("Authorization") != "Bearer new-token" {
							t.Error("wrong candidate")
						}
						w.WriteHeader(status)
						if status == 200 {
							fmt.Fprint(w, `{"id":2,"username":"other"}`)
						}
					default:
						t.Errorf("unexpected request %s", r.URL.Path)
					}
				})
				before := s.cfg.Get()
				var w *httptest.ResponseRecorder
				if mode == "apikey" {
					w = requestJSON(s.handleConfig, "POST", "/api/config", `{"apiKey":"bok_new","authMode":"apikey","testAuth":true}`)
				} else {
					w = requestJSON(s.handleLogin, "POST", "/api/login", `{"username":"other","password":"sample"}`)
				}
				after := s.cfg.Get()
				if NewConfigStore(s.state.dataDir).Get() != after {
					t.Error("disk state differs")
				}
				if status == 200 {
					if w.Code != 200 || after.ProgressUserID != 2 || after.progressScope() == "" || after.Username != "other" || after.AuthMode != mode || after.AuthEpoch != before.AuthEpoch+1 {
						t.Errorf("valid account not committed exactly once, status %d", w.Code)
					}
				} else {
					if w.Code < 400 || after != before {
						t.Errorf("failed verification replaced previous session, status %d", w.Code)
					}
					if status == 503 && w.Code != 502 {
						t.Error("network error classified as invalid credentials")
					}
				}
			})
		}
	}
}

func TestFailedPreferenceWritePreservesReader(t *testing.T) {
	store := NewConfigStore(t.TempDir())
	before := store.Get()
	if err := os.Mkdir(store.path+".tmp", 0700); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateReader([]byte(`{"fontSize":55}`)); err == nil || store.Get() != before {
		t.Fatal("failed preference write published to memory")
	}
}

func TestConcurrentRefreshSharesFailureAndCanRetry(t *testing.T) {
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	s := fakeSyncServer(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
			w.WriteHeader(503)
			return
		}
		fmt.Fprint(w, `{"accessToken":"new","refreshToken":"second"}`)
	})
	cfg := s.cfg.Get()
	cfg.APIKey, cfg.AuthMode, cfg.AccessToken, cfg.RefreshToken = "", "password", "old", "first"
	cfg.verifyProgressOwner(3)
	if err := s.cfg.Save(cfg); err != nil {
		t.Fatal(err)
	}
	const clients = 12
	results := make(chan error, clients)
	refresh := func() { _, err := s.client.tryRefreshToken(cfg); results <- err }
	go refresh()
	<-started
	var ready sync.WaitGroup
	ready.Add(clients - 1)
	for i := 1; i < clients; i++ {
		go func() { ready.Done(); refresh() }()
	}
	ready.Wait()
	// Hold the simulated request until all consumers have had a chance to join.
	time.Sleep(50 * time.Millisecond)
	close(release)
	for i := 0; i < clients; i++ {
		if err := <-results; !errors.Is(err, errRefreshUnavailable) {
			t.Errorf("different refresh result: %v", err)
		}
	}
	if calls.Load() != 1 || s.cfg.Get() != cfg {
		t.Fatal("failed renewal retried in parallel or changed credentials")
	}
	fresh, err := s.client.tryRefreshToken(cfg)
	if err != nil || calls.Load() != 2 || fresh.AccessToken != "new" || fresh.progressScope() != cfg.progressScope() {
		t.Fatalf("independent retry failed: %v", err)
	}
}

func TestRefreshDoesNotBlockOrReinstatePreviousAccount(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	s := fakeSyncServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "first") {
			close(started)
			<-release
			fmt.Fprint(w, `{"accessToken":"obsolete","refreshToken":"old"}`)
			return
		}
		fmt.Fprint(w, `{"accessToken":"new","refreshToken":"third"}`)
	})
	before := s.cfg.Get()
	before.APIKey, before.AuthMode, before.AccessToken, before.RefreshToken = "", "password", "A", "first"
	before.verifyProgressOwner(3)
	if err := s.cfg.Save(before); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := s.client.tryRefreshToken(before); done <- err }()
	<-started
	next := before
	next.clearAuth()
	next.AccessToken, next.RefreshToken = "B", "second"
	next.verifyProgressOwner(4)
	if err := s.cfg.Save(next); err != nil {
		close(release)
		t.Fatal(err)
	}
	current := make(chan error, 1)
	go func() { _, err := s.client.tryRefreshToken(next); current <- err }()
	select {
	case err := <-current:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(2 * time.Second):
		t.Error("new account queued behind obsolete network request")
	}
	close(release)
	if !errors.Is(<-done, errSessionRejected) {
		t.Fatal("old session should be obsolete")
	}
	after := s.cfg.Get()
	if after.AccessToken != "new" || after.RefreshToken != "third" || after.progressScope() != next.progressScope() {
		t.Fatal("older credentials returned")
	}
}

func TestAccountErrorsExplainTransportWithoutEchoingTheRequest(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
		code int
	}{
		{&url.Error{Op: "Get", URL: "https://private.example", Err: &net.DNSError{Name: "private.example", IsNotFound: true}}, "localizar", 502},
		{&url.Error{Op: "Get", URL: "https://private.example", Err: context.DeadlineExceeded}, "demasiado", 502},
		{&url.Error{Op: "Get", URL: "https://private.example", Err: x509.CertificateInvalidError{Cert: &x509.Certificate{}, Reason: x509.Expired}}, "reloj", 502},
		{&url.Error{Op: "Get", URL: "https://private.example", Err: x509.UnknownAuthorityError{}}, "HTTPS", 502},
		{errors.New("HTTP 403: <body>private</body>"), "denegado", 403},
		{errors.New("HTTP 503: private"), "HTTP 503", 502},
		{errSessionRejected, "HTTP 401", 401},
	} {
		w := httptest.NewRecorder()
		writeAccountError(w, tc.err)
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.want) || strings.Contains(w.Body.String(), "private") {
			t.Errorf("unexpected %d %s", w.Code, w.Body.String())
		}
	}
}

func TestSessionWithoutRefreshIsVisible(t *testing.T) {
	s := fakeSyncServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/auth/login" {
			fmt.Fprint(w, `{"accessToken":"private-token"}`)
			return
		}
		fmt.Fprint(w, `{"id":2,"username":"reader"}`)
	})
	s.lockscreen = NewLockscreenManager(s.cfg, s.client, s.state.dataDir, "")
	for _, w := range []*httptest.ResponseRecorder{
		requestJSON(s.handleLogin, "POST", "/api/login", `{"username":"reader","password":"sample"}`),
		requestJSON(s.handleConfig, "GET", "/api/config", ""),
		requestJSON(s.handleConfig, "POST", "/api/config", `{"testAuth":true}`),
	} {
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"hasRefreshToken":false`) || strings.Contains(w.Body.String(), "private-token") {
			t.Errorf("incorrect session flags: %s", w.Body.String())
		}
	}
}

func TestIndependentReaderPreferencesSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	s := &Server{cfg: NewConfigStore(dir), state: NewStateStore(dir, t.TempDir())}
	settings := []string{`{"fontSize":56,"fontFamily":"file:Mia.ttf","night":true}`, `{"pdfCrop":false,"pdfDpi":210}`, `{"viewMode":"list"}`}
	var wg sync.WaitGroup
	for _, patch := range settings {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := requestJSON(s.handleReaderPrefs, "POST", "/api/reader-prefs", patch)
			if w.Code != 200 {
				t.Errorf("%s returned %d", patch, w.Code)
			}
		}()
	}
	wg.Wait()
	prefs := NewConfigStore(dir).Get().Reader
	if !prefs.Night || prefs.FontSize != 56 || prefs.FontFamily != "file:Mia.ttf" || prefs.PdfCrop || prefs.PdfDpi != 210 || prefs.MarginX != 56 || prefs.ViewMode != "list" {
		t.Fatalf("preferences lost after restart: %+v", prefs)
	}
	for _, bad := range []string{"null", "[]", `{"viewMode":"grid","pdfCrop":"no"}`} {
		w := requestJSON(s.handleReaderPrefs, "POST", "/api/reader-prefs", bad)
		if w.Code != 400 || s.cfg.Get().Reader != prefs {
			t.Errorf("accepted invalid prefs %s", bad)
		}
	}
	h := requestJSON(s.handleHealth, "GET", "/api/health", "")
	if h.Code != 200 || !strings.Contains(h.Body.String(), `"viewMode":"list"`) {
		t.Fatal(h.Body.String())
	}
}

func TestFlushReportsPartialSuccessAndMissingSession(t *testing.T) {
	s := fakeSyncServer(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"results":[{"fileId":11,"status":"saved"}]}`)
	})
	scope := s.cfg.Get().progressScope()
	for _, id := range []int{11, 12} {
		if err := s.state.SaveProgress(&LocalProgress{FileID: id, ProgressScope: scope, Page: 2, Dirty: true}); err != nil {
			t.Fatal(err)
		}
	}
	w := requestJSON(s.handleSyncFlush, "POST", "/api/sync/flush", "")
	if w.Code != 502 || !strings.Contains(w.Body.String(), `"pendingSync":1`) || !strings.Contains(w.Body.String(), `"syncedCount":1`) {
		t.Fatalf("partial progress: %s", w.Body.String())
	}
	requestJSON(s.handleLogout, "POST", "/api/logout", "")
	if w := requestJSON(s.handleSyncFlush, "POST", "/api/sync/flush", ""); w.Code != 409 {
		t.Fatalf("incorrect success for no session: %s", w.Body.String())
	}
	if len(s.state.DirtyProgressList(scope)) != 1 {
		t.Fatal("logout dropped unsent page")
	}
}

func TestUSBAccountAndReadStatus(t *testing.T) {
	var updates atomic.Int32
	s := fakeSyncServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "bok_usb" {
			t.Errorf("wrong account")
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/api/v1/auth/me":
			fmt.Fprint(w, `{"id":7,"username":"reader"}`)
		case "/api/v1/books/8/status":
			updates.Add(1)
			var body struct{ Status string }
			if r.Method != "PATCH" || json.NewDecoder(r.Body).Decode(&body) != nil || body.Status != "read" {
				t.Error("wrong change of status")
			}
			w.WriteHeader(204)
		case "/api/v1/books/8":
			w.WriteHeader(503)
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(404)
		}
	})
	c := s.cfg.Get()
	c.clearAuth()
	c.AuthMode, c.APIKey = "apikey", "bok_usb"
	if err := s.cfg.Save(c); err != nil {
		t.Fatal(err)
	}
	if c.progressScope() != "" {
		t.Fatal("unverified USB session")
	}
	w := requestJSON(s.handleDesk, "POST", "/api/desk", `{"op":"desk"}`)
	scope := NewConfigStore(s.state.dataDir).Get().progressScope()
	if w.Code != 200 || scope == "" || !strings.Contains(w.Body.String(), scope) {
		t.Fatal("USB credentials did not become associated with the verified reader")
	}
	setStatus := func(sc, status string) int {
		w := httptest.NewRecorder()
		body, _ := json.Marshal(map[string]string{"scope": sc, "status": status})
		s.handleSetBookStatus(w, httptest.NewRequest("POST", "/api/book/8/status", strings.NewReader(string(body))), 8)
		return w.Code
	}
	if setStatus("previous", "read") != 409 || setStatus(scope, "unknown") != 400 || setStatus(scope, "read") != 200 || updates.Load() != 1 {
		t.Fatal("read status or account guard failed")
	}
	copy := &LocalBook{BookID: 8, FileID: 12, Title: "Offline", ProgressScope: scope, FilePath: writeTestEPUB(t, exampleRefs), Format: "epub"}
	if err := s.state.PutLocalBook(copy); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	s.handleBookDetail(w, httptest.NewRequest("GET", "/api/book/8", nil), 8)
	if !strings.Contains(w.Body.String(), "Offline") || !strings.Contains(w.Body.String(), `"online":false`) {
		t.Fatal(w.Body.String())
	}
	w = requestJSON(s.handleDownloads, "GET", "/api/downloads", "")
	if !strings.Contains(w.Body.String(), "Offline") || !strings.Contains(w.Body.String(), `"localOnly":true`) {
		t.Fatal("a different account's download did not remain local")
	}
	s.epub = NewEpubManager()
	defer s.epub.Evict(12)
	w = requestJSON(s.handleTools, "GET", "/api/tools?op=find&file=12&q=texto", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"total":3`) {
		t.Fatal(w.Body.String())
	}
}

func TestRemotePDFPercentageAfterRemoval(t *testing.T) {
	s := &Server{state: NewStateStore(t.TempDir(), t.TempDir())}
	p := &LocalProgress{FileID: 8, BookID: 2, Format: "pdf", ProgressScope: "a", TotalPages: 320, Page: 2, Dirty: true}
	if err := s.state.SaveProgress(p); err != nil {
		t.Fatal(err)
	}
	conflict := ReadingProgressWriteResult{FileID: 8, Status: "superseded", Progress: ReadingProgressEntry{FileID: 8, Percentage: 75}}
	if ok, err := s.applyProgressResult(p, conflict); !ok || err != nil {
		t.Fatal(err)
	}
	restored, ok := s.state.GetScopedProgress("a", 8)
	if !ok || restored.Page != 240 || restored.Dirty {
		t.Fatalf("restored position %+v", restored)
	}
}
