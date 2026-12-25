package main

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newResetTestApp(t *testing.T, dir string) *App {
	t.Helper()
	return &App{
		dir:         dir,
		st:          state{Config: Config{Token: "tok", SMBUser: "u", SMBPass: "p"}},
		subs:        map[chan struct{}]bool{},
		isos:        map[string]*isoFS{},
		winShares:   map[string]*winShareState{},
		captures:    map[string]*captureState{},
		cowOverlays: map[string]*cowOverlayRef{},
		cowBusy:     map[string]bool{},
		cowBaseRefs: map[string]int{},
		shutdown:    make(chan struct{}),
	}
}

func writeResetTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestResetRequiresConfirmation(t *testing.T) {
	dir := t.TempDir()
	a := newResetTestApp(t, dir)
	keep := filepath.Join(dir, "images", "keep.iso")
	writeResetTestFile(t, keep, "iso")

	for _, tc := range []struct {
		name, method, body string
		code               int
	}{
		{"method", http.MethodGet, "", http.StatusMethodNotAllowed},
		{"bad json", http.MethodPost, "{", http.StatusBadRequest},
		{"missing phrase", http.MethodPost, `{}`, http.StatusBadRequest},
		{"wrong phrase", http.MethodPost, `{"confirm":"reset"}`, http.StatusBadRequest},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, "/api/reset", strings.NewReader(tc.body))
		a.hReset(rec, req)
		if rec.Code != tc.code {
			t.Fatalf("%s: status = %d, want %d (body %q)", tc.name, rec.Code, tc.code, rec.Body.String())
		}
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("a rejected reset changed the data folder: %v", err)
	}
	select {
	case <-a.shutdown:
		t.Fatal("a rejected reset shut Bootbeam down")
	default:
	}
}

func TestResetErasesManagedDataAndRecreatesLayout(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	linked := filepath.Join(outside, "linked.iso")
	writeResetTestFile(t, linked, "linked")
	a := newResetTestApp(t, dir)

	for _, name := range []string{
		filepath.Join("images", "uploaded.iso"),
		filepath.Join("ipxe", "ipxe.efi"),
		filepath.Join("disks", "disk-0123456789abcdef.vhd"),
		filepath.Join("overlays", "disk-0123456789abcdef", "aabbccddeeff.cow"),
		filepath.Join("drivers", "TestNIC", "net.inf"),
		"state.json",
		"state.json.tmp",
		"bootbeam.log",
		"easypxe.log",
	} {
		writeResetTestFile(t, filepath.Join(dir, name), "x")
	}
	// Open log, image and capture handles must be closed before Windows will
	// let their folders and files be removed.
	logFile, err := os.OpenFile(filepath.Join(dir, "bootbeam.log"), os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	oldLogOutput := log.Writer()
	defer log.SetOutput(oldLogOutput)
	a.logFile = logFile
	log.SetOutput(io.MultiWriter(os.Stderr, a.logFile))
	isoFile, err := os.Open(filepath.Join(dir, "images", "uploaded.iso"))
	if err != nil {
		t.Fatal(err)
	}
	a.isos["img"] = &isoFS{f: isoFile}
	captureFile, err := os.OpenFile(filepath.Join(dir, "disks", "disk-0123456789abcdef.vhd"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	capture := &captureState{State: "running", f: captureFile}
	a.captures["aabbccddeeff"] = capture

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/reset", bytes.NewBufferString(`{"confirm":"RESET"}`))
	a.hReset(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %q", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"status":"reset"`) {
		t.Fatalf("body = %q", rec.Body.String())
	}
	select {
	case <-a.shutdown:
	default:
		t.Fatal("reset did not shut Bootbeam down")
	}

	for _, name := range []string{"images", "ipxe", "disks", "overlays"} {
		entries, err := os.ReadDir(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(entries) != 0 {
			t.Fatalf("%s still contains %v", name, entries)
		}
	}
	for _, name := range []string{"drivers", "state.json", "state.json.tmp", "bootbeam.log", "easypxe.log"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s was not removed (err %v)", name, err)
		}
	}
	if b, err := os.ReadFile(linked); err != nil || string(b) != "linked" {
		t.Fatalf("linked file outside the data folder changed: %q, %v", b, err)
	}
	if _, err := logFile.Stat(); err == nil {
		t.Fatal("open log handle was not closed")
	}
	if _, err := isoFile.Stat(); err == nil {
		t.Fatal("open ISO handle was not closed")
	}
	if capture.State != "failed" || capture.f != nil {
		t.Fatalf("capture was not cancelled: state=%q file=%v", capture.State, capture.f)
	}
	if _, err := captureFile.Stat(); err == nil {
		t.Fatal("open capture handle was not closed")
	}
}
