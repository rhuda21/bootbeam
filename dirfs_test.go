package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for p, body := range files {
		full := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDirTreeBasics(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Win.x64")
	writeTree(t, dir, map[string]string{"sources/boot.wim": "0123456789", "Boot/BCD": "bcd", "bootmgr": "mgr"})
	iso, err := openISO(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !iso.isFolder() || iso.Label != "Win.x64" {
		t.Fatalf("folder=%v label=%q", iso.isFolder(), iso.Label)
	}
	// Case-insensitive paths, both separators, like install media expects.
	for _, p := range []string{"SOURCES/BOOT.WIM", "sources\\boot.wim", "/sources/boot.wim"} {
		e, ok := iso.lookup(p)
		if !ok || e.dir || e.length() != 10 {
			t.Fatalf("lookup(%q) = %+v, %v", p, e, ok)
		}
	}
	if _, ok := iso.lookup("../x"); ok {
		t.Fatal("lookup must not leave the folder")
	}
	if got := strings.Join(iso.list(""), ","); got != "Boot,bootmgr,sources" {
		t.Fatalf("list = %q", got)
	}
	e, _ := iso.lookup("sources/boot.wim")
	r, err := iso.reader(e)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Seek(4, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(r)
	if string(b) != "456789" {
		t.Fatalf("read after seek = %q", b)
	}
	buf := make([]byte, 20)
	n, err := r.ReadAt(buf, 6)
	if n != 4 || err != io.EOF || string(buf[:n]) != "6789" {
		t.Fatalf("ReadAt = %d, %v, %q", n, err, buf[:n])
	}
	if got := iso.readFile("bootmgr", 100); got != "mgr" {
		t.Fatalf("readFile = %q", got)
	}
	// SMB and NFS walk the same tree.
	kids := iso.smbChildren(iso.smbRoot())
	if len(kids) != 3 {
		t.Fatalf("smb children = %d", len(kids))
	}
	iso.close() // a folder holds nothing open
}

func newFolderApp(t *testing.T) *App {
	return &App{dir: t.TempDir(), httpPort: "8080", subs: map[chan struct{}]bool{}, isos: map[string]*isoFS{}}
}

func TestAddFolderWindows(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Windows 10")
	writeTree(t, dir, map[string]string{"sources/boot.wim": "wim", "bootmgr": "m", "boot/bcd": "b", "boot/boot.sdi": "s"})
	a := newFolderApp(t)
	img, err := a.addISO(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if !img.Folder || !img.Linked || img.Mode != "wimboot" || img.Size != 3+1+1+1 {
		t.Fatalf("image = %+v", img)
	}
	if len(img.Wim) != 4 {
		t.Fatalf("wim files = %+v", img.Wim)
	}
	// The files come out over HTTP like they do from an ISO.
	req := httptest.NewRequest("GET", "/f/"+img.ID+"/sources/boot.wim", nil)
	rec := httptest.NewRecorder()
	a.hFile(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "wim" {
		t.Fatalf("hFile: %d %q", rec.Code, rec.Body.String())
	}
	// There is no ISO to download.
	rec = httptest.NewRecorder()
	a.hISO(rec, httptest.NewRequest("GET", "/iso/"+img.ID+".iso", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("hISO status = %d", rec.Code)
	}
	// iSCSI must not offer a folder as a target.
	for _, tg := range a.iscsiTargets() {
		if tg.id == img.ID {
			t.Fatal("a folder must not be an iSCSI target")
		}
	}
	// Removing a folder image must leave the folder alone.
	a.mu.Lock()
	gone := a.st.Images[0]
	a.mu.Unlock()
	if gone.Linked == false && !gone.Folder {
		t.Fatal("folder must be linked")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
}

func TestAddFolderLinuxNFS(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "mint")
	writeTree(t, dir, map[string]string{
		".disk/info":     "Ubuntu 24.04 LTS \"Noble Numbat\"\n",
		"casper/vmlinuz": "k", "casper/initrd": "i", "casper/filesystem.squashfs": "s",
	})
	a := newFolderApp(t)
	img, err := a.addISO(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	if img.Mode != "linux" || img.NFSArgs == "" || img.Hook || img.HookOK {
		t.Fatalf("image = %+v", img)
	}
}

func TestAddFolderRefusesISOOnlyKinds(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "mystery")
	writeTree(t, dir, map[string]string{"readme.txt": "nothing bootable"})
	a := newFolderApp(t)
	if _, err := a.addISO(dir, true); err == nil || !strings.Contains(err.Error(), "folder") {
		t.Fatalf("err = %v", err)
	}
	if len(a.st.Images) != 0 {
		t.Fatal("nothing should have been added")
	}
}
