package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOfflinePageBoundsOrderAndSearch(t *testing.T) {
	s := fakeSyncServer(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(401) })
	for i := 1; i <= 14; i++ {
		scope := s.cfg.Get().progressScope()
		if i == 14 {
			scope = "other"
		}
		if err := s.state.PutLocalBook(&LocalBook{FileID: i, BookID: i, ProgressScope: scope, Title: fmt.Sprintf("Libro %02d", i), SeriesName: "Prueba", Format: "pdf"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ page, want, first, size int }{{0, 0, 1, 6}, {1, 1, 7, 6}, {99, 2, 13, 1}, {-1, 0, 1, 6}} {
		w := requestJSON(s.handleLibrary, "GET", fmt.Sprintf("/api/library?q=prueba&format=pdf&sort=title&dir=asc&page=%d&size=6", tc.page), "")
		var data struct {
			Online      bool
			Page, Total int
			Items       []EnrichedBook
		}
		if json.Unmarshal(w.Body.Bytes(), &data) != nil || data.Online || data.Page != tc.want || data.Total != 13 || len(data.Items) != tc.size || data.Items[0].ID != tc.first {
			t.Fatalf("page %d: total=%d got=%d len=%d", tc.page, data.Total, data.Page, len(data.Items))
		}
	}
}

func TestMixedFormatUsesChosenEdition(t *testing.T) {
	s := fakeSyncServer(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"items":[{"id":8,"title":"Manual","files":[{"id":1,"format":"epub","role":"primary"},{"id":2,"format":"pdf","role":"content"}]}],"total":1,"page":0,"size":6}`)
	})
	for format, want := range map[string]int{"pdf": 2, "epub": 1, "": 1} {
		w := requestJSON(s.handleLibrary, "GET", "/api/library?format="+format, "")
		var page struct{ Items []EnrichedBook }
		if json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Items) != 1 || page.Items[0].FileID != want || len(page.Items[0].AllFiles) != 2 {
			t.Fatalf("filter %s: %s", format, w.Body)
		}
	}
}

func TestHomeAndCoverFollowAccount(t *testing.T) {
	s := fakeSyncServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "bok_test" {
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/api/v1/books/query":
			fmt.Fprint(w, `{"items":[{"id":8,"title":"Original","files":[{"id":1,"format":"epub"}]}],"total":1}`)
		case "/api/v1/libraries":
			fmt.Fprint(w, "[]")
		case "/api/v1/books/8/thumbnail":
			fmt.Fprint(w, "original-cover")
		default:
			w.WriteHeader(404)
		}
	})
	home := func() string { return requestJSON(s.handleHome, "GET", "/api/home", "").Body.String() }
	cover := func() string {
		w := httptest.NewRecorder()
		s.handleCover(w, httptest.NewRequest("GET", "/api/cover/8", nil), 8)
		return w.Body.String()
	}
	if !strings.Contains(home(), "Original") || cover() != "original-cover" {
		t.Fatal("failed to prime cache")
	}
	original := s.cfg.Get()
	second := original
	second.clearAuth()
	second.APIKey = "bok_other"
	second.verifyProgressOwner(9)
	if err := s.cfg.Save(second); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(home(), "Original") || cover() == "original-cover" {
		t.Fatal("cache crossed accounts")
	}
	original.AccessToken = ""
	if err := s.cfg.Save(original); err != nil {
		t.Fatal(err)
	}
	if cover() != "original-cover" {
		t.Fatal("lost original cover")
	}
}
