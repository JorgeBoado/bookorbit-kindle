package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

type LocalBook struct {
	LibraryID     int       `json:"libraryId,omitempty"`
	CollectionIDs []int     `json:"collectionIds,omitempty"`
	LinkedLegacy  bool      `json:"linkedLegacy,omitempty"`
	ProgressScope string    `json:"progressScope,omitempty"`
	BookID        int       `json:"bookId"`
	FileID        int       `json:"fileId"`
	Format        string    `json:"format"` // "epub" or "pdf"
	Title         string    `json:"title"`
	Authors       []string  `json:"authors"`
	SeriesName    string    `json:"seriesName,omitempty"`
	SeriesIndex   any       `json:"seriesIndex,omitempty"`
	FilePath      string    `json:"filePath"`
	SizeBytes     int64     `json:"sizeBytes"`
	HasCover      bool      `json:"hasCover"`
	DownloadedAt  time.Time `json:"downloadedAt"`
	LastOpenedAt  time.Time `json:"lastOpenedAt,omitempty"`
}

type LocalProgress struct {
	ResolveEPUB   bool    `json:"resolveEpub,omitempty"` // The copy was removed before its server position arrived.
	ProgressScope string  `json:"progressScope,omitempty"`
	BookID        int     `json:"bookId"`
	FileID        int     `json:"fileId"`
	Format        string  `json:"format"`
	Percentage    float64 `json:"percentage"` // 0..100
	CFI           string  `json:"cfi,omitempty"`
	ChapterIndex  int     `json:"chapterIndex"`
	ChapterFrac   float64 `json:"chapterFrac"` // 0..1 within chapter
	Page          int     `json:"page"`        // 1-based for PDF
	TotalPages    int     `json:"totalPages"`  // for PDF
	UpdatedAt     string  `json:"updatedAt"`   // RFC3339 UTC
	Revision      uint64  `json:"revision,omitempty"`
	Dirty         bool    `json:"dirty"` // needs push to server
	LastSyncedAt  string  `json:"lastSyncedAt,omitempty"`
}

type DownloadStatus struct {
	Scope      string `json:"-"`
	BookID     int    `json:"bookId"`
	FileID     int    `json:"fileId"`
	Active     bool   `json:"active"`
	Downloaded int64  `json:"downloaded"`
	Total      int64  `json:"total"`
	Percent    int    `json:"percent"`
	Error      string `json:"error,omitempty"`
}

type StateFile struct {
	Books    map[string]*LocalBook     `json:"books"`    // keyed by strconv(fileId)
	Progress map[string]*LocalProgress `json:"progress"` // keyed by scope and fileId; legacy keys are local-only
}

type StateStore struct {
	loadErr   error
	mu        sync.RWMutex
	dataDir   string
	booksDir  string
	coversDir string
	cacheDir  string
	statePath string
	cacheMu   sync.Mutex
	state     StateFile
	downloads map[int]*DownloadStatus
}

func NewStateStore(dataDir, cacheDir string) *StateStore {
	booksDir := filepath.Join(dataDir, "books")
	coversDir := filepath.Join(dataDir, "covers")
	_ = os.MkdirAll(booksDir, 0755)
	_ = os.MkdirAll(coversDir, 0755)
	_ = os.MkdirAll(cacheDir, 0755)

	st := &StateStore{
		dataDir:   dataDir,
		booksDir:  booksDir,
		coversDir: coversDir,
		cacheDir:  cacheDir,
		statePath: filepath.Join(dataDir, "state.json"),
		state: StateFile{
			Books:    map[string]*LocalBook{},
			Progress: map[string]*LocalProgress{},
		},
		downloads: map[int]*DownloadStatus{},
	}
	st.load()
	return st
}

func (s *StateStore) load() {
	b, err := os.ReadFile(s.statePath)
	if os.IsNotExist(err) {
		return
	}
	var sf *StateFile
	if err != nil || json.Unmarshal(b, &sf) != nil || sf == nil {
		s.loadErr = fmt.Errorf("no se pudo leer state.json, se conserva el original")
		return
	}
	if sf.Books == nil {
		sf.Books = map[string]*LocalBook{}
	}
	if sf.Progress == nil {
		sf.Progress = map[string]*LocalProgress{}
	}
	for k, bk := range sf.Books {
		if bk == nil {
			delete(sf.Books, k)
			continue
		}
		if _, err := os.Stat(bk.FilePath); os.IsNotExist(err) {
			delete(sf.Books, k)
		}
	}
	for k, p := range sf.Progress {
		if p == nil {
			delete(sf.Progress, k)
		}
	}
	s.state = *sf
}

func (s *StateStore) saveLocked() error {
	if s.loadErr != nil {
		return s.loadErr
	}
	return atomicWriteJSON(s.statePath, s.state)
}

func keyFor(id int) string {
	return fmt.Sprintf("%d", id)
}

func (s *StateStore) BookFilePath(bookID, fileID int, format string) string {
	return filepath.Join(s.booksDir, fmt.Sprintf("%d_%d.%s", bookID, fileID, format))
}

func (s *StateStore) CoverFilePath(scope string, bookID int) string {
	return filepath.Join(s.coversDir, scope, fmt.Sprintf("%d.jpg", bookID))
}

func (s *StateStore) GetLocalBook(fileID int) (*LocalBook, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.state.Books[keyFor(fileID)]
	if !ok {
		return nil, false
	}
	cp := *b
	return &cp, true
}

func (s *StateStore) GetLocalBookByBookID(scope string, bookID int) (*LocalBook, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, b := range s.state.Books {
		if b.BookID == bookID && b.ProgressScope == scope {
			cp := *b
			return &cp, true
		}
	}
	return nil, false
}

func (s *StateStore) ListLocalBooks() []*LocalBook {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*LocalBook, 0, len(s.state.Books))
	for _, b := range s.state.Books {
		cp := *b
		out = append(out, &cp)
	}
	return out
}

func (s *StateStore) PutLocalBook(b *LocalBook) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *b
	key := keyFor(b.FileID)
	prev := s.state.Books[key]
	s.state.Books[key] = &cp
	if err := s.saveLocked(); err != nil {
		if prev == nil {
			delete(s.state.Books, key)
		} else {
			s.state.Books[key] = prev
		}
		return err
	}
	// The persisted book is now the sole source of download completion.
	delete(s.downloads, b.FileID)
	return nil
}

func (s *StateStore) TouchBookOpened(fileID int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.state.Books[keyFor(fileID)]; ok {
		old := b.LastOpenedAt
		b.LastOpenedAt = time.Now().UTC()
		if s.saveLocked() != nil {
			b.LastOpenedAt = old
		}
	}
}

func (s *StateStore) DeleteLocalBook(fileID int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleteLocalBookLocked(fileID)
}

// Both manual removal and automatic cleanup must leave a readable copy if
// committing state fails. Positions and marks are deliberately independent.
func (s *StateStore) deleteLocalBookLocked(fileID int) error {
	key := keyFor(fileID)
	book := s.state.Books[key]
	if book == nil {
		return nil
	}
	delete(s.state.Books, key)
	if err := s.saveLocked(); err != nil {
		s.state.Books[key] = book
		return err
	}
	if err := os.Remove(book.FilePath); err != nil && !os.IsNotExist(err) {
		s.state.Books[key] = book
		return errors.Join(err, s.saveLocked())
	}
	delete(s.downloads, fileID)
	_ = os.RemoveAll(filepath.Join(s.cacheDir, "pdf", key))
	return nil
}

func progressKey(scope string, fileID int) string {
	if scope == "" {
		return keyFor(fileID)
	}
	return scope + ":" + keyFor(fileID)
}

func (s *StateStore) GetProgress(fileID int) (*LocalProgress, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	scope := ""
	if book := s.state.Books[keyFor(fileID)]; book != nil {
		scope = book.ProgressScope
	}
	return s.getScopedProgressLocked(scope, fileID)
}

func (s *StateStore) GetScopedProgress(scope string, fileID int) (*LocalProgress, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.getScopedProgressLocked(scope, fileID)
}

func (s *StateStore) getScopedProgressLocked(scope string, fileID int) (*LocalProgress, bool) {
	p, ok := s.state.Progress[progressKey(scope, fileID)]
	if !ok {
		return nil, false
	}
	cp := *p
	return &cp, true
}

func (s *StateStore) SaveProgress(p *LocalProgress) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveProgressLocked(p)
}

func (s *StateStore) SaveBookProgress(p *LocalProgress) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Derive scope in the same critical section as saving, so adoption
	// cannot interleave with a page turn.
	book := s.state.Books[keyFor(p.FileID)]
	if book == nil || p.ProgressScope != "" && book.ProgressScope != p.ProgressScope ||
		book.BookID != 0 && p.BookID != 0 && book.BookID != p.BookID ||
		book.Format != "" && p.Format != "" && book.Format != p.Format {
		return fmt.Errorf("la descarga ha cambiado, vuelve a abrir el libro")
	}
	if book.BookID != 0 {
		p.BookID = book.BookID
	}
	if book.Format != "" {
		p.Format = book.Format
	}
	p.ProgressScope = book.ProgressScope
	return s.saveProgressLocked(p)
}

func (s *StateStore) saveProgressLocked(p *LocalProgress) error {
	key := progressKey(p.ProgressScope, p.FileID)
	prev := s.state.Progress[key]
	cp := *p
	if cp.UpdatedAt == "" {
		cp.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if err := s.commitProgressLocked(key, prev, &cp); err != nil {
		return err
	}
	*p = cp
	return nil
}

// commitProgressLocked publishes a revision only when it was persisted.
func (s *StateStore) commitProgressLocked(key string, prev, next *LocalProgress) error {
	next.Revision = 1
	if prev != nil {
		next.Revision = prev.Revision + 1
	}
	s.state.Progress[key] = next
	if err := s.saveLocked(); err != nil {
		if prev == nil {
			delete(s.state.Progress, key)
		} else {
			s.state.Progress[key] = prev
		}
		return err
	}
	return nil
}

// ReplaceProgressIfCurrent applies a sync response to exactly the revision it
// belongs to, not to a later page turn. A nil expected value means no local row.
func (s *StateStore) ReplaceProgressIfCurrent(expected, replacement *LocalProgress) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := progressKey(replacement.ProgressScope, replacement.FileID)
	current := s.state.Progress[key]
	if expected == nil {
		if current != nil {
			return false, nil
		}
	} else if current == nil || *current != *expected {
		return false, nil
	}
	cp := *replacement
	if err := s.commitProgressLocked(key, current, &cp); err != nil {
		return false, err
	}
	return true, nil
}

// AdoptLegacyProgress is only called after an explicit authenticated match.
func (s *StateStore) AdoptLegacyProgress(fileID int, path, scope string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := keyFor(fileID)
	book := s.state.Books[key]
	if scope == "" || book == nil || book.FilePath != path || book.ProgressScope != "" {
		return fmt.Errorf("la descarga local ha cambiado")
	}
	scopedKey := progressKey(scope, fileID)
	if s.state.Progress[scopedKey] != nil {
		return fmt.Errorf("ya hay progreso para esa cuenta; se conserva el local sin vincular")
	}
	scopedBook := *book
	scopedBook.ProgressScope = scope
	scopedBook.LinkedLegacy = true
	s.state.Books[key] = &scopedBook
	if old := s.state.Progress[key]; old != nil {
		scopedProgress := *old
		scopedProgress.ProgressScope = scope
		scopedProgress.Revision = 1
		// Retain the real reading date so an older Kindle position cannot
		// win against newer remote progress merely because it was linked now.
		scopedProgress.Dirty = !parseTimeSafe(scopedProgress.UpdatedAt).IsZero()
		scopedProgress.LastSyncedAt = ""
		s.state.Progress[scopedKey] = &scopedProgress
	}
	if err := s.saveLocked(); err != nil {
		s.state.Books[key] = book
		delete(s.state.Progress, scopedKey)
		return err
	}
	return nil
}

func (s *StateStore) DirtyProgressList(scope string) []*LocalProgress {
	if scope == "" {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []*LocalProgress
	for _, p := range s.state.Progress {
		if p.Dirty && p.ProgressScope == scope {
			cp := *p
			out = append(out, &cp)
		}
	}
	return out
}

func (s *StateStore) SetDownloadStatus(st *DownloadStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *st
	s.downloads[st.FileID] = &cp
}

// Read registration and transfer together. PutLocalBook replaces an active
// status with a completed book in one critical section.
func (s *StateStore) downloadSnapshot(fileID int) (*LocalBook, *DownloadStatus) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if book := s.state.Books[keyFor(fileID)]; book != nil {
		cp := *book
		return &cp, nil
	}
	if st := s.downloads[fileID]; st != nil {
		cp := *st
		return nil, &cp
	}
	return nil, nil
}

// Home responses can contain private reading history. Never use a shared
// fallback for credentials whose server/user identity has not been verified.
func (s *StateStore) SaveLibraryCache(scope string, page *BooksPage) {
	if scope == "" {
		return
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	_ = atomicWriteJSON(filepath.Join(s.dataDir, "library_cache-"+scope+".json"), page)
}

func (s *StateStore) LoadLibraryCache(scope string) *BooksPage {
	if scope == "" {
		return nil
	}
	var page BooksPage
	raw, err := os.ReadFile(filepath.Join(s.dataDir, "library_cache-"+scope+".json"))
	if err != nil || json.Unmarshal(raw, &page) != nil {
		return nil
	}
	return &page
}

func (s *StateStore) catalogBooks(scope string) []*LocalBook {
	books := s.ListLocalBooks()
	visible := books[:0]
	for _, book := range books {
		if book.ProgressScope == scope || book.ProgressScope == "" {
			visible = append(visible, book)
		}
	}
	return visible
}

func (s *StateStore) ClearEphemeralCache() error {
	// The PDF renderer owns this subdirectory only.
	return os.RemoveAll(filepath.Join(s.cacheDir, "pdf"))
}

// Keep memberships learned while online for old downloads as well. A
// collection query proves one membership, only a full detail replaces the set.
func (s *StateStore) rememberMembership(scope string, items []EnrichedBook, full bool) {
	if scope == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := map[string]*LocalBook{}
	for _, item := range items {
		key := keyFor(item.FileID)
		book := s.state.Books[key]
		if book == nil || book.BookID != item.ID || book.ProgressScope != scope {
			continue
		}
		next := *book
		if item.LibraryID > 0 {
			next.LibraryID = item.LibraryID
		}
		if full && item.CollectionIDs != nil {
			next.CollectionIDs = slices.Clone(item.CollectionIDs)
		} else {
			for _, id := range item.CollectionIDs {
				if !slices.Contains(next.CollectionIDs, id) {
					next.CollectionIDs = append(slices.Clone(next.CollectionIDs), id)
				}
			}
		}
		if next.LibraryID != book.LibraryID || !slices.Equal(next.CollectionIDs, book.CollectionIDs) {
			if previous[key] == nil {
				previous[key] = book
			}
			s.state.Books[key] = &next
		}
	}
	if len(previous) > 0 && s.saveLocked() != nil {
		for key, book := range previous {
			s.state.Books[key] = book
		}
	}
}

// Only the last verified list for this server and user may be reused offline.
func catalogList[T any](server *Server, cfg Config, name string, fetch func() ([]T, error)) ([]T, error) {
	s, scope := server.state, cfg.progressScope()
	items, err := fetch()
	if !server.cfg.Get().sameAuthSession(cfg) {
		return nil, errors.New("cambió la cuenta")
	}
	if scope == "" {
		return items, err
	}
	path := filepath.Join(s.dataDir, name+"-"+scope+".json")
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if err == nil {
		_ = atomicWriteJSON(path, items)
		return items, nil
	}
	var saved []T
	if readReadingFile(path, &saved) != nil {
		return nil, err
	}
	return saved, err
}
