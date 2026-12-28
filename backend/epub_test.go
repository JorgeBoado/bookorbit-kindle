package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestEPUB(t *testing.T, refs string) string {
	t.Helper()
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	files := map[string]string{
		"META-INF/container.xml": `<container><rootfiles><rootfile full-path="OPS/package.opf"/></rootfiles></container>`,
		"OPS/package.opf": `<package><metadata><title>Mi libro</title><creator>Autora</creator></metadata><manifest>
   <item id="intro" href="uno%201.xhtml" media-type="application/xhtml+xml"/>
   <item id="missing" href="no.xhtml" media-type="application/xhtml+xml"/>
   <item id="note" href="nota.xhtml" media-type="application/xhtml+xml"/>
   <item id="end" href="fin.xhtml" media-type="application/xhtml+xml"/>
   <item id="nav" href="nav.xhtml" properties="nav"/>
  </manifest><spine>` + refs + `</spine></package>`,
		"OPS/uno 1.xhtml":  `<html><body><p>Texto sencillo <a href="nota.xhtml#cita">nota</a></p><img src="prueba%201.png"/></body></html>`,
		"OPS/nota.xhtml":   `<body><p id="cita">Una nota al pie</p></body>`,
		"OPS/fin.xhtml":    `<body><p>Última página</p></body>`,
		"OPS/prueba 1.png": "\x89PNG\r\n\x1a\n",
		"OPS/nav.xhtml": `<nav epub:type="landmarks"><a href="nota.xhtml">Omitir</a></nav>
    <nav epub:type="toc"><ol><li><a href="uno%201.xhtml">Texto &amp; <em>más</em></a><ol>
    <li><a href="nota.xhtml#cita">Aclaración</a></li></ol></li><li><a href="no.xhtml">Inexistente</a></li>
    <li><a href="fin.xhtml">Final</a></li></ol></nav>`,
	}
	for name, data := range files {
		w, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "book.epub")
	if err := os.WriteFile(path, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

const exampleRefs = `<itemref idref="intro"/><itemref idref="note" linear="no"/><itemref idref="missing"/><itemref idref="end"/>`

func TestEPUBNavigationAndProgress(t *testing.T) {
	file := writeTestEPUB(t, exampleRefs)
	manager := NewEpubManager()
	ep, err := manager.Open(8, file)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Evict(8)
	if ep.meta.LinearCount != 2 || len(ep.meta.Spine) != 3 || ep.meta.Spine[1].CFIStep != 8 || ep.meta.Spine[2].CFIStep != 4 || ep.meta.Spine[1].EndPct != 100 {
		t.Fatalf("wrong reading order: %+v", ep.meta)
	}
	toc := ep.meta.TOC
	if len(toc) != 3 || toc[0].Title != "Texto & más" || toc[1].Level != 1 || toc[1].SpineIndex != 2 || toc[1].Fragment != "cita" || toc[2].Title != "Final" {
		t.Fatalf("toc=%+v", toc)
	}
	for _, c := range []struct {
		cfi      string
		pct      float64
		index    int
		fraction float64
	}{
		{"epubcfi(/6/8[end]!/4/2/1:2)", 75, 1, 0.5},
		{"epubcfi(/6/4!/4/2/1:2)", 12, 2, 0},
		{"epubcfi(/6/6!/4/2/1:2)", 25, 0, 0.5},
		{"epubcfi(/6/3!/4/2/1:2)", 100, 1, 1},
		{"", 175, 1, 1}, {"", -10, 0, 0},
	} {
		i, frac := ep.ResolvePosition(c.cfi, c.pct)
		if i != c.index || frac != c.fraction {
			t.Errorf("%+v => %d, %.3f", c, i, frac)
		}
	}
	ch, err := ep.getChapter(0, "", "")
	if err != nil || !strings.Contains(ch.HTML, `data-epub-spine="2"`) || !strings.Contains(ch.HTML, `/api/local/8/epub/asset/OPS/prueba%201.png`) {
		t.Fatalf("chapter=%+v err=%v", ch, err)
	}
	if _, typ, err := ep.ReadAsset("OPS/prueba%201.png"); err != nil || typ != "image/png" {
		t.Fatalf("asset %s, %v", typ, err)
	}
	if _, _, err := ep.ReadAsset("OPS/package.opf"); err == nil {
		t.Error("wrong media type accepted")
	}
	if _, err := ep.getChapter(-1, "", ""); err == nil {
		t.Error("invalid chapter accepted")
	}
	s := &Server{epub: manager, state: NewStateStore(t.TempDir(), t.TempDir())}
	if err := s.state.PutLocalBook(&LocalBook{FileID: 8, BookID: 2, Format: "epub", FilePath: file}); err != nil {
		t.Fatal(err)
	}
	response := requestJSON(s.findText, "GET", "/api/search?file=8&q=última", "")
	var results struct {
		Hits []struct {
			Index int
			Label string
		}
		Total int
	}
	if json.Unmarshal(response.Body.Bytes(), &results) != nil || len(results.Hits) != 1 || results.Total != 3 || results.Hits[0].Index != 1 || results.Hits[0].Label != "Final" {
		t.Fatal(response.Body.String())
	}
}

func TestMissingEPUBAndLargeEntry(t *testing.T) {
	for _, refs := range []string{"", `<itemref idref="missing"/>`, `<itemref idref="invalid"/>`} {
		if ep, err := parseEpub(1, writeTestEPUB(t, refs)); err == nil {
			ep.zr.Close()
			t.Error("accepted a book with no available chapter")
		}
	}
	if _, err := readZipFile(&zip.File{FileHeader: zip.FileHeader{UncompressedSize64: 32<<20 + 1}}); err == nil {
		t.Error("expected an explicit limit error")
	}
	ncx := `<ncx><navMap><navPoint><navLabel><text>Wrong</text></navLabel><content src="absent.xhtml"/>
   <navPoint><navLabel><text>Right</text></navLabel><content src="real.xhtml#ok"/></navPoint></navPoint></navMap></ncx>`
	toc := parseNcxTOC([]byte(ncx), ".", map[string]int{"real.xhtml": 2})
	if len(toc) != 1 || toc[0].SpineIndex != 2 || toc[0].Title != "Right" {
		t.Fatalf("%+v", toc)
	}
}

func TestEPUBCacheAfterReplacement(t *testing.T) {
	file := writeTestEPUB(t, exampleRefs)
	manager := NewEpubManager()
	open := func(id int, path string) *openedEpub {
		ep, err := manager.Open(id, path)
		if err != nil {
			t.Fatal(err)
		}
		return ep
	}
	old := open(1, file)
	open(1, writeTestEPUB(t, exampleRefs))
	if _, err := old.getChapter(0, "", ""); err == nil {
		t.Error("replaced handle remained open")
	}
	for i := 1; i <= 4; i++ {
		manager.Evict(i)
		open(i, file)
		defer manager.Evict(i)
	}
	if len(manager.cache) != 4 || len(manager.order) != 4 || manager.cache[1] == nil {
		t.Fatal(manager.order)
	}
	open(5, file)
	defer manager.Evict(5)
	if len(manager.cache) != 4 || manager.cache[1] != nil {
		t.Fatal(manager.order)
	}
}
