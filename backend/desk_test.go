package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestRequests(t *testing.T) {
	s := fakeSyncServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/book-requests/availability" || r.Method != "POST" {
			t.Error(r.URL)
		}
		var body struct{ Items []map[string]string }
		json.NewDecoder(r.Body).Decode(&body)
		if len(body.Items) != 1 || body.Items[0]["mediaKind"] != "ebook" || body.Items[0]["author"] != "Ana" {
			t.Error(body)
		}
		w.Write([]byte(`[{"ownedBookId":7}]`))
	})
	post := func(raw string, code int) string {
		w := httptest.NewRecorder()
		s.handleDesk(w, httptest.NewRequest("POST", "/api/desk", strings.NewReader(raw)))
		if w.Code != code {
			t.Errorf("%d: %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	post(`{"op":"approve","id":9,"scope":"other"}`, 409)
	prefix := `{"scope":"` + s.cfg.Get().progressScope() + `",`
	post(prefix+`"op":"check","work":{"title":"Test","authors":["Ana"]}}`, 200)
	post(prefix+`"op":"submit","work":{"title":" "}}`, 400)
	post(prefix+`"op":"save","key":"jobs","value":[4,6]}`, 200)
	if !strings.Contains(post(prefix+`"op":"finishedJob","id":4}`, 200), `"jobs":[6]`) {
		t.Fatal("wrong job removed")
	}
	if !strings.Contains(post(prefix+`"op":"finishedJob","id":6}`, 200), `"jobs":[]`) {
		t.Fatal("last finished job must return an empty list")
	}
	for _, op := range []string{"cancel", "approve", "reject"} {
		m, path, _ := (deskCommand{Op: op, ID: 8}).route()
		if m != "POST" || !strings.HasSuffix(path, "/8/"+op) || strings.Contains(path, "admin") != (op != "cancel") {
			t.Fatal(path)
		}
	}
}

func TestFinishedBooksAndCleanup(t *testing.T) {
	s := fakeSyncServer(t, func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected network call") })
	scope := s.cfg.Get().progressScope()
	path := s.state.BookFilePath(8, 17, "epub")
	b := &LocalBook{BookID: 8, FileID: 17, ProgressScope: scope, FilePath: path, Title: "Libro", Format: "epub"}
	if err := os.WriteFile(path, []byte("sample"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.state.PutLocalBook(b); err != nil {
		t.Fatal(err)
	}
	post := func(op string, rev uint64, code int) string {
		body, _ := json.Marshal(deskCommand{Op: op, Scope: scope, ID: 17, Rating: 4, Revision: rev, Key: "auto", Value: json.RawMessage(`{"cleanup":true}`)})
		w := httptest.NewRecorder()
		s.handleDesk(w, httptest.NewRequest("POST", "/api/desk", strings.NewReader(string(body))))
		if w.Code != code {
			t.Fatalf("%s: %d %s", op, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	post("finish", 0, 200)
	if strings.Count(post("finish", 0, 200), `"rating":4`) != 1 {
		t.Fatal("duplicate completion")
	}
	p := &LocalProgress{FileID: 17, BookID: 8, Percentage: 100, Dirty: true}
	save := func() {
		if err := s.state.SaveBookProgress(p); err != nil {
			t.Fatal(err)
		}
	}
	save()
	post("retire", p.Revision, 409)
	post("save", 0, 200)
	post("retire", p.Revision, 409)
	p.Dirty = false
	p.LastSyncedAt = "2026-12-13T10:00:00Z"
	save()
	post("retire", p.Revision-1, 409)
	s.state.TouchBookOpened(17)
	post("retire", p.Revision, 409)
	post("finish", 0, 200)
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	post("retire", p.Revision, 200)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("local copy retained")
	}
	if _, ok := s.state.GetScopedProgress(scope, 17); !ok {
		t.Fatal("lost progress")
	}
}

func TestIncompleteRequestsAndAvailability(t *testing.T) {
	for _, tc := range []struct {
		op, raw string
		want    bool
	}{
		{"mine", `{"items":[{"id":7,"title":"Book","authors":["Ana"],"status":"approved"}],"total":1}`, true},
		{"mine", `{"items":[],"total":0}`, true},
		{"queue", `{"items":null,"total":4}`, false},
		{"available", `{"items":[null],"total":1}`, false},
		{"mine", `{"items":[{"id":7,"title":"A","authors":"Ana","status":"pending"}],"total":1}`, false},
		{"check", `[{}]`, false}, {"check", `[null]`, false}, {"check", `[{"alreadySubscribed":false}]`, true},
		{"submit", "", false}, {"submit", `{"request":{"id":17},"subscribed":true}`, true},
		{"approve", "", true},
	} {
		if validRequestReply(tc.op, json.RawMessage(tc.raw)) != tc.want {
			t.Errorf("%s unexpectedly returned %v for %s", tc.op, !tc.want, tc.raw)
		}
	}
	s := fakeSyncServer(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	input := `{"scope":"` + s.cfg.Get().progressScope() + `","op":"submit","work":{"title":"A"}}`
	w := requestJSON(s.handleDesk, "POST", "/api/desk", input)
	if w.Code != 502 || !strings.Contains(w.Body.String(), "Mis peticiones") {
		t.Fatalf("unconfirmed submission: %d %s", w.Code, w.Body.String())
	}
}

func TestWrongMatchedBookRejected(t *testing.T) {
	s := fakeSyncServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"id":12,"title":"Other edition","files":[{"id":82,"format":"epub"}]}`))
	})
	if _, err := s.client.GetBookDetail(11); err == nil {
		t.Fatal("mismatched detail accepted")
	}
}
