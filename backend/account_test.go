package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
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
	if err := store.UpdateReader(ReaderPrefs{FontSize: 55}); err == nil || store.Get() != before {
		t.Fatal("failed preference write published to memory")
	}
}
