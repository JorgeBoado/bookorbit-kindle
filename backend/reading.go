package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// Stats contain only device totals, never titles or credentials.
type readingDay struct {
	Seconds int `json:"seconds"`
	Pages   int `json:"pages"`
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	s.readingMu.Lock()
	defer s.readingMu.Unlock()
	path := filepath.Join(s.state.dataDir, "reading-days.json")
	days := map[string]readingDay{}
	if err := readReadingFile(path, &days); err != nil || days == nil {
		writeErr(w, 500, "No se pudo leer el historial")
		return
	}
	switch r.Method {
	case "POST":
		var event readingDay
		if json.NewDecoder(r.Body).Decode(&event) != nil || event.Seconds < 0 || event.Seconds > 300 || event.Pages < 0 || event.Pages > 1 {
			writeErr(w, 400, "Intervalo inválido")
			return
		}
		key := time.Now().Format(time.DateOnly)
		d := days[key]
		d.Seconds += event.Seconds
		d.Pages += event.Pages
		days[key] = d
		if err := atomicWriteJSON(path, days); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
	case "GET":
	default:
		writeErr(w, 405, "method not allowed")
		return
	}
	now := time.Now()
	var week readingDay
	for i := 0; i < 7; i++ {
		d := days[now.AddDate(0, 0, -i).Format(time.DateOnly)]
		week.Seconds += d.Seconds
		week.Pages += d.Pages
	}
	var stat syscall.Statfs_t
	var free uint64
	if syscall.Statfs(s.state.dataDir, &stat) == nil {
		free = uint64(stat.Bavail) * uint64(stat.Bsize)
	}
	writeJSON(w, 200, map[string]any{"today": days[now.Format(time.DateOnly)], "week": week, "days": days, "date": now.Format(time.DateOnly), "free": free})
}

func readReadingFile(path string, v any) error {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

type readingMark struct {
	ID    int    `json:"id,omitempty"`
	CFI   string `json:"cfi,omitempty"`
	Page  *int   `json:"pageIndex,omitempty"`
	Title string `json:"title,omitempty"`
	Text  string `json:"text,omitempty"`
}

func (m readingMark) key() string {
	if m.Page != nil {
		return fmt.Sprintf("page:%d", *m.Page)
	}
	return m.CFI + "\x00" + m.Text
}

func (m readingMark) valid(format string) bool {
	if format == "pdf" {
		return m.Page != nil && *m.Page >= 0 && m.CFI == "" && m.Text == ""
	}
	return m.Page == nil && len(m.CFI) > 0 && len(m.CFI) <= 2000 && len(m.Text) <= 16000
}

func (s *Server) marksPath(b *LocalBook, scope string) string {
	return filepath.Join(s.state.dataDir, "marks", fmt.Sprintf("%d-%d-%x.json", b.BookID, b.FileID, []byte(scope)))
}

func (s *Server) handleMarks(w http.ResponseWriter, r *http.Request) {
	fileID, _ := strconv.Atoi(r.URL.Query().Get("fileId"))
	s.syncWriteMu.Lock()
	defer s.syncWriteMu.Unlock()
	b, ok := s.state.GetLocalBook(fileID)
	if !ok {
		writeErr(w, 404, "Descarga no encontrada")
		return
	}
	if b.ProgressScope != "" && b.ProgressScope != s.cfg.Get().progressScope() {
		writeErr(w, 403, "Abre la cuenta de esta descarga")
		return
	}
	params := r.URL.Query()
	if params.Has("scope") && (params.Get("scope") != b.ProgressScope || params.Get("bookId") != keyFor(b.BookID)) {
		writeErr(w, 409, "La descarga ha cambiado. Vuelve a abrir el libro.")
		return
	}
	path := s.marksPath(b, b.ProgressScope)
	var marks []readingMark
	if err := readReadingFile(path, &marks); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	switch r.Method {
	case "POST":
		if r.URL.Query().Get("onlySync") == "1" {
			break
		}
		var m readingMark
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 32768)).Decode(&m) != nil || !m.valid(b.Format) || len(m.Title) > 500 {
			writeErr(w, 400, "Marca no válida")
			return
		}
		m.ID = 0
		duplicate := false
		for _, old := range marks {
			if old.key() == m.key() {
				duplicate = true
				break
			}
		}
		if !duplicate {
			marks = append(marks, m)
			if err := atomicWriteJSON(path, marks); err != nil {
				writeErr(w, 500, err.Error())
				return
			}
		}
	case "GET":
	default:
		writeErr(w, 405, "method not allowed")
		return
	}
	synced := false
	if r.Method == "POST" && r.URL.Query().Get("sync") == "1" && b.ProgressScope != "" {
		synced = s.syncMarks(b, &marks, path) == nil
	}
	// Linking a position is not consent to upload pre-existing highlights.
	// Keep legacy files separate and merge them for display only.
	if b.LinkedLegacy && b.ProgressScope != "" {
		var legacy []readingMark
		if err := readReadingFile(s.marksPath(b, ""), &legacy); err != nil {
			writeErr(w, 500, "No se pudieron leer las marcas anteriores")
			return
		}
		known := map[string]bool{}
		for _, m := range marks {
			known[m.key()] = true
		}
		for _, m := range legacy {
			if !known[m.key()] && m.valid(b.Format) {
				m.ID = 0
				marks = append(marks, m)
				known[m.key()] = true
			}
		}
	}
	writeJSON(w, 200, map[string]any{"items": marks, "synced": synced, "localOnly": b.ProgressScope == ""})
}

// Read before posting to reconcile acknowledgements lost during Wi-Fi sleep.
func (s *Server) syncMarks(b *LocalBook, marks *[]readingMark, path string) error {
	kinds := []string{"bookmarks"}
	if b.Format == "epub" {
		kinds = append(kinds, "annotations")
	}
	for _, kind := range kinds {
		base := fmt.Sprintf("/api/v1/books/%d/%s", b.BookID, kind)
		query := fmt.Sprintf("?readerFileId=%d", b.FileID)
		if b.Format == "pdf" {
			query += "&kind=page"
		}
		var remote []readingMark
		if err := s.client.doJSON("GET", base+query, nil, &remote); err != nil {
			return err
		}
		if remote == nil {
			return fmt.Errorf("lista de marcas incompleta")
		}
		known := map[string]bool{}
		unresolved := map[int]bool{}
		for _, m := range remote {
			if m.ID <= 0 {
				return fmt.Errorf("marca sin identificador")
			}
			if m.valid(b.Format) && (m.Text != "") == (kind == "annotations") {
				known[m.key()] = true
			} else {
				// Other readers can return a mark with no compatible position.
				unresolved[m.ID] = true
			}
		}
		merged := make([]readingMark, 0)
		for _, m := range *marks {
			if (m.Text != "") != (kind == "annotations") {
				merged = append(merged, m)
				continue
			}
			if known[m.key()] {
				continue
			}
			if m.ID != 0 {
				if unresolved[m.ID] {
					merged = append(merged, m)
				}
				continue
			}
			payload := map[string]any{"bookFileId": b.FileID}
			if m.Page != nil {
				payload["page"] = *m.Page
			} else {
				payload["cfi"] = m.CFI
			}
			if m.Text != "" {
				payload["text"] = m.Text
				payload["style"] = "underline"
			} else {
				payload["title"] = m.Title
			}
			var reply readingMark
			if err := s.client.doJSON("POST", base, payload, &reply); err != nil {
				return err
			}
			if reply.ID <= 0 {
				return fmt.Errorf("marca sin confirmar")
			}
			m.ID = reply.ID
			merged = append(merged, m)
		}
		for _, m := range remote {
			if known[m.key()] {
				merged = append(merged, m)
				delete(known, m.key())
			}
		}
		if err := atomicWriteJSON(path, merged); err != nil {
			return err
		}
		*marks = merged
	}
	return nil
}
