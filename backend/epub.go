package main

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/net/html"
)

type EpubTOCItem struct {
	Title      string `json:"title"`
	Href       string `json:"href"`
	SpineIndex int    `json:"spineIndex"`
	Fragment   string `json:"fragment,omitempty"`
	Level      int    `json:"level"`
}

type EpubSpineItem struct {
	CFIStep  int     `json:"cfiStep"` // itemref position in the original package
	Index    int     `json:"index"`
	ID       string  `json:"id"`
	Href     string  `json:"href"`
	Title    string  `json:"title"`
	Weight   int     `json:"weight"`   // approx text chars
	StartPct float64 `json:"startPct"` // 0..100
	EndPct   float64 `json:"endPct"`   // 0..100
}

type EpubMeta struct {
	LinearCount int             `json:"linearCount"` // optional sections follow the reading order
	FileID      int             `json:"fileId"`
	Title       string          `json:"title"`
	Author      string          `json:"author"`
	Spine       []EpubSpineItem `json:"spine"`
	TOC         []EpubTOCItem   `json:"toc"`
	TotalChars  int             `json:"totalChars"`
}

type openedEpub struct {
	filePath string
	opfDir   string
	zr       *zip.ReadCloser
	byName   map[string]*zip.File
	meta     EpubMeta
}

type EpubManager struct {
	mu    sync.Mutex
	cache map[int]*openedEpub
	order []int
}

func NewEpubManager() *EpubManager {
	return &EpubManager{
		cache: map[int]*openedEpub{},
	}
}

func (m *EpubManager) Evict(fileID int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.evictLocked(fileID)
}

func (m *EpubManager) evictLocked(fileID int) {
	if ep, ok := m.cache[fileID]; ok {
		for i, id := range m.order {
			if id == fileID {
				m.order = append(m.order[:i], m.order[i+1:]...)
				break
			}
		}
		_ = ep.zr.Close()
		delete(m.cache, fileID)
	}
}

func (m *EpubManager) Open(fileID int, filePath string) (*openedEpub, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ep, ok := m.cache[fileID]; ok && ep.filePath == filePath {
		return ep, nil
	}
	ep, err := parseEpub(fileID, filePath)
	if err != nil {
		return nil, err
	}
	// Keep at most 4 EPUB zip handles open to save Kindle RAM
	m.evictLocked(fileID)
	if len(m.order) >= 4 {
		m.evictLocked(m.order[0])
	}
	m.cache[fileID] = ep
	m.order = append(m.order, fileID)
	return ep, nil
}

// ---- XML structures ----

type containerXML struct {
	Rootfiles []struct {
		FullPath string `xml:"full-path,attr"`
	} `xml:"rootfiles>rootfile"`
}

type opfPackage struct {
	Metadata struct {
		Title   []string `xml:"title"`
		Creator []string `xml:"creator"`
	} `xml:"metadata"`
	Manifest struct {
		Items []struct {
			ID         string `xml:"id,attr"`
			Href       string `xml:"href,attr"`
			MediaType  string `xml:"media-type,attr"`
			Properties string `xml:"properties,attr"`
		} `xml:"item"`
	} `xml:"manifest"`
	Spine struct {
		TOC      string `xml:"toc,attr"`
		Itemrefs []struct {
			IDRef  string `xml:"idref,attr"`
			Linear string `xml:"linear,attr"`
		} `xml:"itemref"`
	} `xml:"spine"`
}

type ncxDoc struct {
	NavMap struct {
		Points []ncxPoint `xml:"navPoint"`
	} `xml:"navMap"`
}

type ncxPoint struct {
	Label struct {
		Text string `xml:"text"`
	} `xml:"navLabel"`
	Content struct {
		Src string `xml:"src,attr"`
	} `xml:"content"`
	Children []ncxPoint `xml:"navPoint"`
}

func readZipFile(zf *zip.File) ([]byte, error) {
	const maxEntry = 32 << 20
	if zf.UncompressedSize64 > maxEntry {
		return nil, fmt.Errorf("la sección supera el límite de 32 MiB del lector")
	}
	rc, err := zf.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxEntry+1))
	if len(data) > maxEntry {
		return nil, fmt.Errorf("la sección supera el límite de 32 MiB del lector")
	}
	return data, err
}

func resolveEpubPath(baseDir, rel string) string {
	rel = strings.TrimSpace(rel)
	if unesc, err := url.PathUnescape(rel); err == nil {
		rel = unesc
	}
	if baseDir == "" || baseDir == "." {
		return strings.TrimPrefix(path.Clean("/"+rel), "/")
	}
	return strings.TrimPrefix(path.Clean("/"+baseDir+"/"+rel), "/")
}

var tagStripRe = regexp.MustCompile(`<[^>]+>`)
var spaceCollapseRe = regexp.MustCompile(`\s+`)

func estimateTextWeight(htmlBytes []byte) int {
	// Fast estimate of readable text length inside <body>
	s := string(htmlBytes)
	lower := strings.ToLower(s)
	if idx := strings.Index(lower, "<body"); idx >= 0 {
		s = s[idx:]
	}
	plain := tagStripRe.ReplaceAllString(s, " ")
	plain = spaceCollapseRe.ReplaceAllString(strings.TrimSpace(plain), " ")
	if len(plain) < 50 {
		return 50
	}
	return len(plain)
}

func parseEpub(fileID int, filePath string) (*openedEpub, error) {
	zr, err := zip.OpenReader(filePath)
	if err != nil {
		return nil, fmt.Errorf("error abriendo EPUB: %w", err)
	}
	byName := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		name := strings.TrimPrefix(path.Clean("/"+f.Name), "/")
		byName[name] = f
	}

	// 1. container.xml
	opfPath := ""
	if cf, ok := byName["META-INF/container.xml"]; ok {
		b, err := readZipFile(cf)
		if err == nil {
			var c containerXML
			if xml.Unmarshal(b, &c) == nil && len(c.Rootfiles) > 0 {
				opfPath = strings.TrimPrefix(path.Clean("/"+c.Rootfiles[0].FullPath), "/")
			}
		}
	}
	if opfPath == "" {
		// Fallback: find first .opf file
		for k := range byName {
			if strings.HasSuffix(strings.ToLower(k), ".opf") {
				opfPath = k
				break
			}
		}
	}
	if opfPath == "" {
		zr.Close()
		return nil, fmt.Errorf("no se encontró OPF en el EPUB")
	}

	opfFile, ok := byName[opfPath]
	if !ok {
		zr.Close()
		return nil, fmt.Errorf("OPF no encontrado: %s", opfPath)
	}
	opfBytes, err := readZipFile(opfFile)
	if err != nil {
		zr.Close()
		return nil, err
	}

	var pkg opfPackage
	if err := xml.Unmarshal(opfBytes, &pkg); err != nil {
		zr.Close()
		return nil, fmt.Errorf("error leyendo OPF: %w", err)
	}

	opfDir := path.Dir(opfPath)
	if opfDir == "." {
		opfDir = ""
	}

	type manItem struct {
		href       string
		mediaType  string
		properties string
	}
	manifest := make(map[string]manItem, len(pkg.Manifest.Items))
	var navHref, ncxHref string
	for _, it := range pkg.Manifest.Items {
		full := resolveEpubPath(opfDir, it.Href)
		manifest[it.ID] = manItem{href: full, mediaType: it.MediaType, properties: it.Properties}
		if strings.Contains(" "+strings.Join(strings.Fields(it.Properties), " ")+" ", " nav ") {
			navHref = full
		}
		if it.MediaType == "application/x-dtbncx+xml" || strings.HasSuffix(strings.ToLower(it.Href), ".ncx") {
			ncxHref = full
		}
	}
	if pkg.Spine.TOC != "" {
		if m, ok := manifest[pkg.Spine.TOC]; ok {
			ncxHref = m.href
		}
	}

	// 2. Build spine & text weights
	hrefToSpine := make(map[string]int)
	spine := make([]EpubSpineItem, 0, len(pkg.Spine.Itemrefs))
	// Keep the familiar chapter indexes for existing Kindle progress. Notes
	// are linkable after the main spine, but never interrupt page turns.
	var notes []EpubSpineItem
	for i, ref := range pkg.Spine.Itemrefs {
		mi, ok := manifest[ref.IDRef]
		if !ok || byName[mi.href] == nil {
			continue
		}
		item := EpubSpineItem{ID: ref.IDRef, Href: mi.href, CFIStep: 2 * (i + 1)}
		if strings.EqualFold(ref.Linear, "no") {
			notes = append(notes, item)
		} else {
			spine = append(spine, item)
		}
	}
	if len(spine) == 0 {
		spine, notes = notes, nil
	}
	if len(spine) == 0 {
		zr.Close()
		return nil, fmt.Errorf("el EPUB no contiene capítulos disponibles")
	}
	linearCount := len(spine)
	totalChars := 0
	for i := range spine {
		b, err := readZipFile(byName[spine[i].Href])
		if err != nil {
			zr.Close()
			return nil, fmt.Errorf("no se pudo leer el capítulo %d: %w", i+1, err)
		}
		spine[i].Weight = estimateTextWeight(b)
		totalChars += spine[i].Weight
	}
	spine = append(spine, notes...)
	cum := 0
	for i := range spine {
		spine[i].Index = i
		hrefToSpine[spine[i].Href] = i
		if i >= linearCount {
			continue
		}
		spine[i].StartPct = float64(cum) * 100.0 / float64(totalChars)
		cum += spine[i].Weight
		spine[i].EndPct = float64(cum) * 100.0 / float64(totalChars)
	}

	// 3. Parse TOC (prefer EPUB3 nav, fallback NCX)
	var toc []EpubTOCItem
	if navHref != "" {
		if zf, ok := byName[navHref]; ok {
			if b, err := readZipFile(zf); err == nil {
				toc = parseNavTOC(b, path.Dir(navHref), hrefToSpine)
			}
		}
	}
	if len(toc) == 0 && ncxHref != "" {
		if zf, ok := byName[ncxHref]; ok {
			if b, err := readZipFile(zf); err == nil {
				toc = parseNcxTOC(b, path.Dir(ncxHref), hrefToSpine)
			}
		}
	}

	// Attach TOC titles to spine items for clean footer display
	for _, t := range toc {
		if t.SpineIndex >= 0 && t.SpineIndex < len(spine) && spine[t.SpineIndex].Title == "" {
			spine[t.SpineIndex].Title = t.Title
		}
	}
	for i := range spine {
		if spine[i].Title == "" {
			spine[i].Title = fmt.Sprintf("Sección %d", i+1)
		}
	}
	if len(toc) == 0 {
		for _, sp := range spine[:linearCount] {
			toc = append(toc, EpubTOCItem{
				Title:      sp.Title,
				Href:       sp.Href,
				SpineIndex: sp.Index,
				Level:      0,
			})
		}
	}

	title := ""
	if len(pkg.Metadata.Title) > 0 {
		title = strings.TrimSpace(pkg.Metadata.Title[0])
	}
	author := ""
	if len(pkg.Metadata.Creator) > 0 {
		author = strings.TrimSpace(pkg.Metadata.Creator[0])
	}

	return &openedEpub{
		filePath: filePath,
		opfDir:   opfDir,
		zr:       zr,
		byName:   byName,
		meta: EpubMeta{
			LinearCount: linearCount,
			FileID:      fileID,
			Title:       title,
			Author:      author,
			Spine:       spine,
			TOC:         toc,
			TotalChars:  totalChars,
		},
	}, nil
}

func splitHrefFrag(raw string) (string, string) {
	if idx := strings.IndexByte(raw, '#'); idx >= 0 {
		return raw[:idx], raw[idx+1:]
	}
	return raw, ""
}

func parseNcxTOC(b []byte, ncxDir string, hrefToSpine map[string]int) []EpubTOCItem {
	var doc ncxDoc
	if err := xml.Unmarshal(b, &doc); err != nil {
		return nil
	}
	if ncxDir == "." {
		ncxDir = ""
	}
	var out []EpubTOCItem
	var walk func(pts []ncxPoint, level int)
	walk = func(pts []ncxPoint, level int) {
		for _, p := range pts {
			label := spaceCollapseRe.ReplaceAllString(strings.TrimSpace(p.Label.Text), " ")
			h, frag := splitHrefFrag(p.Content.Src)
			full := resolveEpubPath(ncxDir, h)
			spIdx, ok := hrefToSpine[full]
			if ok && label != "" {
				out = append(out, EpubTOCItem{
					Title:      label,
					Href:       full,
					SpineIndex: spIdx,
					Fragment:   frag,
					Level:      level,
				})
			}
			if len(p.Children) > 0 {
				walk(p.Children, level+1)
			}
		}
	}
	walk(doc.NavMap.Points, 0)
	return out
}

func parseNavTOC(b []byte, navDir string, hrefToSpine map[string]int) []EpubTOCItem {
	root, err := html.Parse(bytes.NewReader(b))
	if err != nil {
		return nil
	}
	// Prefer the actual table of contents over landmarks or the page list.
	var first, toc *html.Node
	for n := range root.Descendants() {
		if n.Type != html.ElementNode || n.Data != "nav" {
			continue
		}
		if first == nil {
			first = n
		}
		for _, a := range n.Attr {
			if (a.Key == "epub:type" && strings.Contains(" "+strings.Join(strings.Fields(a.Val), " ")+" ", " toc ")) ||
				(a.Key == "role" && a.Val == "doc-toc") {
				toc = n
			}
		}
		if toc != nil {
			break
		}
	}
	if toc != nil {
		root = toc
	} else if first != nil {
		root = first
	}
	var out []EpubTOCItem
	for n := range root.Descendants() {
		if n.Type != html.ElementNode || n.Data != "a" {
			continue
		}
		u, ok := localEPUBReference(epubAttr(html.Token{Attr: n.Attr}, "href"))
		if !ok {
			continue
		}
		full := resolveEpubPath(navDir, u.EscapedPath())
		spIdx, ok := hrefToSpine[full]
		if !ok {
			continue
		}
		var label strings.Builder
		for child := range n.Descendants() {
			if child.Type == html.TextNode {
				label.WriteString(child.Data)
			}
		}
		title := strings.Join(strings.Fields(label.String()), " ")
		if title == "" {
			continue
		}
		depth := 0
		for p := n.Parent; p != nil && p != root; p = p.Parent {
			if p.Data == "ol" || p.Data == "ul" {
				depth++
			}
		}
		out = append(out, EpubTOCItem{Title: title, Href: full, SpineIndex: spIdx, Fragment: u.EscapedFragment(), Level: max(0, depth-1)})
	}
	return out
}

// ---- Chapter HTML extraction & URL rewriting ----

type ChapterPayload struct {
	Index      int     `json:"index"`
	Title      string  `json:"title"`
	HTML       string  `json:"html"`
	StartPct   float64 `json:"startPct"`
	EndPct     float64 `json:"endPct"`
	SpineCount int     `json:"spineCount"`
}

func (ep *openedEpub) getChapter(index int, assetOrigin, assetSuffix string) (*ChapterPayload, error) {
	if index < 0 || index >= len(ep.meta.Spine) {
		return nil, fmt.Errorf("índice de capítulo fuera de rango: %d", index)
	}
	sp := ep.meta.Spine[index]
	zf, ok := ep.byName[sp.Href]
	if !ok {
		return nil, fmt.Errorf("capítulo no encontrado en EPUB: %s", sp.Href)
	}
	raw, err := readZipFile(zf)
	if err != nil {
		return nil, err
	}
	s, err := ep.sanitizeChapter(raw, index, assetOrigin+fmt.Sprintf("/api/local/%d/epub/asset/", ep.meta.FileID), assetSuffix)
	if err != nil {
		return nil, err
	}

	return &ChapterPayload{
		Index:      index,
		Title:      sp.Title,
		HTML:       s,
		StartPct:   sp.StartPct,
		EndPct:     sp.EndPct,
		SpineCount: len(ep.meta.Spine),
	}, nil
}

func (ep *openedEpub) ReadAsset(assetPath string) ([]byte, string, error) {
	clean := strings.TrimPrefix(path.Clean("/"+assetPath), "/")
	zf, ok := ep.byName[clean]
	if !ok {
		if unesc, err := url.PathUnescape(clean); err == nil {
			zf, ok = ep.byName[unesc]
		}
	}
	if !ok {
		return nil, "", fmt.Errorf("asset no encontrado: %s", clean)
	}
	b, err := readZipFile(zf)
	if err != nil {
		return nil, "", err
	}
	ct := http.DetectContentType(b)
	switch ct {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp":
	default:
		return nil, "", fmt.Errorf("asset EPUB no es una imagen raster compatible")
	}
	return b, ct, nil
}

func urlPathEscapeSegments(p string) string {
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return strings.Join(segs, "/")
}

// ParseSpineFromCFI extracts 0-based spineIndex from an EPUB CFI like "epubcfi(/6/14!/4/2/...)".
var cfiSpineRe = regexp.MustCompile(`epubcfi\(/6/(\d+)(?:\[(?:\^.|[^\[\]^])*\])?!`)

func ParseSpineFromCFI(cfi string) (int, bool) {
	m := cfiSpineRe.FindStringSubmatch(cfi)
	if len(m) < 2 {
		return 0, false
	}
	step, err := strconv.Atoi(m[1])
	if err != nil || step < 2 || step%2 != 0 {
		return 0, false
	}
	return (step / 2) - 1, true
}

// ResolvePosition picks the chapter and a percentage fallback; the reader resolves text offsets after layout.
func (ep *openedEpub) ResolvePosition(cfi string, pct float64) (int, float64) {
	if len(ep.meta.Spine) == 0 {
		return 0, 0
	}
	if original, ok := ParseSpineFromCFI(cfi); ok {
		for i, sp := range ep.meta.Spine {
			step := sp.CFIStep
			if step == 0 {
				step = 2 * (i + 1)
			}
			if step != 2*(original+1) {
				continue
			}
			span := sp.EndPct - sp.StartPct
			if span > 0 && pct >= sp.StartPct && pct <= sp.EndPct {
				return i, clamp01((pct - sp.StartPct) / span)
			}
			return i, 0
		}
	}
	// Fallback: locate spine item covering pct
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	for _, sp := range ep.meta.Spine {
		if pct <= sp.EndPct || sp.Index == len(ep.meta.Spine)-1 {
			span := sp.EndPct - sp.StartPct
			frac := 0.0
			if span > 0 {
				frac = (pct - sp.StartPct) / span
			}
			return sp.Index, clamp01(frac)
		}
	}
	return 0, 0
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
