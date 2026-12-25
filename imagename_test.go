package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenameImage(t *testing.T) {
	im := &Image{ID: "d", Name: "Debian installer 13", Mode: "linux", Kernel: "install.amd/vmlinuz"}
	other := &Image{ID: "o", Name: "GParted", Mode: "none"}
	a := newWindowsTestApp(t, im, other)
	a.clients = []*Client{{IP: "10.0.0.2", Image: im.Name}}
	auto := &LinuxUnattend{On: true}
	patch := func(name string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{"name": name})
		rec := httptest.NewRecorder()
		a.hImage(rec, httptest.NewRequest(http.MethodPatch, "/api/images/d", bytes.NewReader(body)))
		return rec
	}

	if rec := patch("  Office PCs  "); rec.Code != http.StatusOK {
		t.Fatalf("rename: %d %s", rec.Code, rec.Body)
	}
	if im.Name != "Office PCs" || im.AutoName != "Debian installer 13" {
		t.Errorf("name = %q, detected = %q", im.Name, im.AutoName)
	}
	if a.clients[0].Image != "Office PCs" {
		t.Errorf("the booting computer still shows %q", a.clients[0].Image)
	}
	if m := linuxMethodName(auto, im); m != "preseed" {
		t.Errorf("renaming changed the install method to %q", m)
	}

	for _, bad := range []string{"gparted", "a\nb", strings.Repeat("x", 101)} {
		if rec := patch(bad); rec.Code != http.StatusBadRequest || im.Name != "Office PCs" {
			t.Errorf("%q: status %d, name now %q", bad, rec.Code, im.Name)
		}
	}

	patch("Lab PCs")
	if im.AutoName != "Debian installer 13" {
		t.Errorf("a second rename lost the detected name: %q", im.AutoName)
	}
	patch("")
	if im.Name != "Debian installer 13" || im.AutoName != "" {
		t.Errorf("clearing the name gave %q / %q", im.Name, im.AutoName)
	}
}

// An upper-case name looks like a DVD label, which start-up replaces with the
// Windows product name. It must not replace one the user chose.
func TestRenamedWindowsImageKeepsNameAtStart(t *testing.T) {
	src := filepath.Join(t.TempDir(), "WIN")
	writeTree(t, src, map[string]string{"sources/boot.wim": "x"})
	dir := t.TempDir()
	st, _ := json.Marshal(map[string]any{"images": []map[string]any{
		{"id": "w", "name": "OFFICE", "autoName": "Windows 11", "mode": "wimboot", "path": src, "folder": true, "arch": "amd64"}}})
	if err := os.WriteFile(filepath.Join(dir, "state.json"), st, 0o644); err != nil {
		t.Fatal(err)
	}
	a, err := newApp(dir, "8080")
	if err != nil {
		t.Fatal(err)
	}
	im := a.st.Images[0]
	if im.Name != "OFFICE" || im.AutoName != "Windows 11" {
		t.Errorf("after start: %q / %q", im.Name, im.AutoName)
	}
	im.setDetectedName("Windows 11 Pro")
	if im.Name != "OFFICE" || im.detectedName() != "Windows 11 Pro" {
		t.Errorf("new detection: %q / %q", im.Name, im.detectedName())
	}
}

func TestNoteFamilyTrimmed(t *testing.T) {
	if got := trimNoteFamily(casperNote + " Ubuntu / Mint."); got != casperNote {
		t.Errorf("got %q", got)
	}
	if got := trimNoteFamily(proxmoxNote); got != proxmoxNote {
		t.Errorf("a note without a family changed: %q", got)
	}
}
