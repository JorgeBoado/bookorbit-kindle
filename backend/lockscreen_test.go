package main

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// All commands and recovery records live in a temporary directory.
func fakeLockscreen(t *testing.T, waitScript string, handler http.HandlerFunc) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("BOOKORBIT_LOCK_LOG", filepath.Join(dir, "calls"))
	if waitScript == "" {
		waitScript = "exec /bin/sleep 120"
	}
	for name, script := range map[string]string{
		"lipc-get-prop":   "echo 'screensaver another_service ad_screensaver'",
		"lipc-set-prop":   `echo "$2 $3" >> "$BOOKORBIT_LOCK_LOG"`,
		"lipc-wait-event": waitScript,
		"xrefresh":        "exit 0",
		"fbink":           `echo "draw" >> "$BOOKORBIT_LOCK_LOG"`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	s := fakeSyncServer(t, handler)
	lm := NewLockscreenManager(s.cfg, s.client, s.state.dataDir, filepath.Join(dir, "fbink"))
	lm.statePath = filepath.Join(dir, "stock")
	s.lockscreen = lm
	t.Cleanup(lm.Disable)
	return s, dir
}

func tinyCover(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 3, 4))
	img.Set(1, 1, color.Black)
	var src bytes.Buffer
	if err := png.Encode(&src, img); err != nil {
		t.Fatal(err)
	}
	return src.Bytes()
}
func setTestCover(t *testing.T, s *Server) {
	t.Helper()
	cfg := s.cfg.Get()
	cfg.LockscreenBook = "Actual"
	cfg.LockscreenScope = cfg.progressScope()
	if err := s.cfg.Save(cfg); err != nil {
		t.Fatal(err)
	}
	if err := atomicWriteFile(s.lockscreen.coverPath, tinyCover(t)); err != nil {
		t.Fatal(err)
	}
}
func TestLockscreenWaitsForCoverAndRestoresStock(t *testing.T) {
	s, dir := fakeLockscreen(t, "", nil)
	lm := s.lockscreen
	resp := requestJSON(s.handleLockscreen, "POST", "/api/lockscreen", `{"enabled":true}`)
	if resp.Code != 200 || !s.cfg.Get().LockscreenCover || lm.Status()["active"] != false {
		t.Fatal(resp.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "calls")); !os.IsNotExist(err) {
		t.Fatal("disabled original without a cover")
	}
	setTestCover(t, s)
	lm.StartIfEnabled()
	if lm.Status()["active"] != true {
		t.Fatal(lm.Status())
	}
	for i := 0; i < 4; i++ {
		if err := lm.SetEnabled(false); err != nil {
			t.Fatal(err)
		}
		if err := lm.SetEnabled(true); err != nil {
			t.Fatal(err)
		}
	}
	resp = requestJSON(s.handleLogout, "POST", "/api/logout", "{}")
	if resp.Code != 200 || lm.Status()["active"] != false || lm.Status()["currentBook"] != "" {
		t.Fatal(lm.Status())
	}
	calls, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil || string(calls) != strings.Repeat("unload screensaver\nunload ad_screensaver\nload screensaver\nload ad_screensaver\n", 5) {
		t.Fatalf("calls=%q err=%v", calls, err)
	}
	if _, err := os.Stat(lm.statePath); !os.IsNotExist(err) {
		t.Fatal("recovery file not removed")
	}
}

func TestLockscreenFailuresRemainRecoverable(t *testing.T) {
	s, dir := fakeLockscreen(t, "", nil)
	lm := s.lockscreen
	setTestCover(t, s)
	saved := lm.statePath
	lm.statePath = filepath.Join(dir, "fbink", "stock")
	if err := lm.SetEnabled(true); err == nil {
		t.Fatal("activation without recovery record")
	}
	lm.statePath = saved
	if _, err := os.Stat(filepath.Join(dir, "calls")); !os.IsNotExist(err) {
		t.Fatal("touched blanket before saving original")
	}
	if err := lm.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "lipc-set-prop"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := lm.SetEnabled(false); err == nil {
		t.Fatal("reported success while unable to restore")
	}
	if _, err := os.Stat(saved); err != nil {
		t.Fatal("lost original screensaver configuration")
	}
	if err := os.Chmod(filepath.Join(dir, "lipc-set-prop"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := lm.SetEnabled(false); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "lipc-wait-event"), 0600); err != nil {
		t.Fatal(err)
	}
	resp := requestJSON(s.handleLockscreen, "POST", "/api/lockscreen", `{"enabled":true}`)
	if resp.Code < 400 || lm.Status()["enabled"] != false || lm.Status()["supported"] != false {
		t.Fatal(resp.Body.String())
	}
}

func TestLockscreenExitRestoresOriginal(t *testing.T) {
	s, dir := fakeLockscreen(t, "echo goingToScreenSaver", nil)
	setTestCover(t, s)
	lm := s.lockscreen
	if err := lm.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	for limit := time.Now().Add(4 * time.Second); time.Now().Before(limit); {
		if lm.Status()["active"] == false {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	calls, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil || lm.Status()["active"] != false || !strings.Contains(string(calls), "draw\nload screensaver\n") {
		t.Fatalf("%v %q %v", lm.Status(), calls, err)
	}
}

func TestDisabledLockscreenRejectsLateCover(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	raw := tinyCover(t)
	s, _ := fakeLockscreen(t, "", func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/books/1/") {
			close(started)
			<-release
		}
		w.Write(raw)
	})
	lm := s.lockscreen
	done := make(chan error, 1)
	go func() { done <- lm.requestCover(s.cfg.Get(), 1, "Anterior", false) }()
	<-started
	newer := lm.requestCover(s.cfg.Get(), 2, "Nuevo", false)
	close(release)
	if err := <-done; !errors.Is(err, errStaleCover) || newer != nil || lm.Status()["currentBook"] != "Nuevo" {
		t.Fatalf("late=%v new=%v status=%v", err, newer, lm.Status())
	}
	data, err := os.ReadFile(lm.coverPath)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil || img.Bounds().Dx() != 1080 || img.Bounds().Dy() != 1440 || img.At(0, 0) != (color.Gray{Y: 255}) {
		t.Fatal("bad lockscreen image", err)
	}
	if err := lm.SetEnabled(false); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(lm.requestCover(s.cfg.Get(), 1, "Fuera", true), errStaleCover) {
		t.Fatal("automatic cover re-enabled after disable")
	}
}
