package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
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
	raw := tinyCover(t)
	expected, err := renderCover(raw, false)
	if err != nil {
		t.Fatal(err)
	}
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
			w.Write(raw)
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
	if !strings.Contains(home(), "Original") || cover() != string(expected) {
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
	if strings.Contains(home(), "Original") || cover() == string(expected) {
		t.Fatal("cache crossed accounts")
	}
	original.AccessToken = ""
	if err := s.cfg.Save(original); err != nil {
		t.Fatal(err)
	}
	if cover() != string(expected) {
		t.Fatal("lost original cover")
	}
}

func TestCatalogDetailsAndMembershipOffline(t *testing.T) {
	var offline atomic.Bool
	s := fakeSyncServer(t, func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/api/v1/books/5":
			fmt.Fprint(w, `{"id":5,"title":"Libro","libraryId":8,"authors":[{"id":9,"name":"María"},"José"],"coverSource":"custom","collections":[{"id":6,"name":"Favoritos"}],"files":[{"id":11,"format":"epub","role":"primary"}]}`)
		case "/api/v1/collections/6/books/query":
			fmt.Fprint(w, `{"items":[{"id":9,"title":"Otro","authors":["José"],"files":[{"id":15,"format":"pdf","role":"primary"}]}],"total":1}`)
		case "/api/v1/libraries":
			fmt.Fprint(w, `[{"id":8,"name":"Popular"}]`)
		case "/api/v1/collections":
			fmt.Fprint(w, `[{"id":6,"name":"Favoritos","bookCount":2}]`)
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(404)
		}
	})
	for _, b := range []*LocalBook{{BookID: 5, FileID: 11, Title: "Libro", Format: "epub"}, {BookID: 9, FileID: 15, Title: "Otro", Format: "pdf"}, {BookID: 10, FileID: 12, Title: "Sin grupo", Format: "pdf"}} {
		b.ProgressScope = s.cfg.Get().progressScope()
		b.FilePath = s.state.BookFilePath(b.BookID, b.FileID, b.Format)
		if err := os.WriteFile(b.FilePath, []byte("test"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := s.state.PutLocalBook(b); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	s.handleBookDetail(rec, httptest.NewRequest("GET", "/api/book/5", nil), 5)
	var detail struct {
		Book   EnrichedBook
		Online bool
	}
	if json.Unmarshal(rec.Body.Bytes(), &detail) != nil || !detail.Online || !detail.Book.HasCover || strings.Join(detail.Book.Authors, "/") != "María/José" || detail.Book.LibraryID != 8 || !detail.Book.Downloaded {
		t.Fatal(rec.Body)
	}
	members := requestJSON(s.handleLibrary, "GET", "/api/library?collectionId=6", "")
	if members.Code != 200 {
		t.Fatal(members.Body)
	}
	for _, remote := range []bool{true, false} {
		offline.Store(!remote)
		libraries := requestJSON(s.handleLibraries, "GET", "/api/libraries", "")
		colls := requestJSON(s.handleCollections, "GET", "/api/collections", "")
		if !strings.Contains(libraries.Body.String(), "Popular") || !strings.Contains(colls.Body.String(), "Favoritos") {
			t.Fatalf("libraries=%s collections=%s", libraries.Body, colls.Body)
		}
	}
	s.state = NewStateStore(s.state.dataDir, s.state.cacheDir)
	for filter, want := range map[string]int{"libraryId=8": 1, "collectionId=6": 2, "collectionId=99": 0, "": 3} {
		rec := requestJSON(s.handleLibrary, "GET", "/api/library?"+filter, "")
		var page struct {
			Items  []EnrichedBook
			Online bool
		}
		if json.Unmarshal(rec.Body.Bytes(), &page) != nil || page.Online || len(page.Items) != want {
			t.Fatalf("%s: %s", filter, rec.Body)
		}
	}
	cfg := s.cfg.Get()
	cfg.clearAuth()
	cfg.APIKey = "bok_other"
	cfg.verifyProgressOwner(7)
	if err := s.cfg.Save(cfg); err != nil {
		t.Fatal(err)
	}
	if res := requestJSON(s.handleCollections, "GET", "/api/collections", ""); strings.Contains(res.Body.String(), "Favoritos") {
		t.Fatal("collections leaked across accounts")
	}
}
