package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestAssignedDiskDoesNotLoop(t *testing.T) {
	const mac, size = "52:54:00:00:00:01", 16 << 20
	installer := &Image{ID: "inst", Name: "Fedora", Mode: "linux", Kernel: "images/pxeboot/vmlinuz", Args: "inst.repo={FILES} ip=dhcp"}
	a := newWindowsTestApp(t, installer)
	disk := &Disk{ID: "disk-0123456789ab", Name: "Win disk", Path: filepath.Join(a.dir, "d.vhd"), Size: size, Attached: true}
	if err := createDiskImage(disk.Path, size, "vhd-dynamic"); err != nil {
		t.Fatal(err)
	}
	a.st.Disks = []*Disk{disk}
	a.st.DiskAssignments = map[string]string{mac: disk.ID}
	a.iscsiAddr = ":3260"

	get := func(query string) string {
		rec := httptest.NewRecorder()
		a.hMenu(rec, httptest.NewRequest(http.MethodGet, "http://10.0.0.1:8080/menu.ipxe?mac="+mac+query, nil))
		return rec.Body.String()
	}
	isMenu := func(s string) bool { return strings.Contains(s, "choose --default reloadmenu") }
	skipRe := regexp.MustCompile(`chain http://10\.0\.0\.1:8080/menu\.ipxe\?\S*(&skip=\S+)`)
	next := func(s string) string { // the address the script goes to afterwards
		m := skipRe.FindStringSubmatch(s)
		if m == nil {
			t.Fatalf("the script does not say what to skip:\n%s", s)
		}
		return m[1]
	}

	// Empty: the menu, with the installer attaching the disk.
	s := get("")
	if !isMenu(s) || !strings.Contains(s, "Win disk is empty") || !strings.Contains(s, "sanhook --drive 0x80 iscsi:") {
		t.Fatalf("empty disk:\n%s", s)
	}
	if s = get(next(s)); !isMenu(s) {
		t.Fatalf("the menu did not stay open:\n%s", s)
	}
	if l := a.listDiskOverlays(disk.ID, size); len(l) != 0 {
		t.Fatalf("looking at the disk created an overlay: %v", l)
	}

	// Installed by this computer: the data is only in its overlay.
	overlay, release, err := a.acquireCOW(disk.ID+"/525400000001", disk.Path, filepath.Join(a.dir, "overlays", disk.ID, "525400000001.cow"), size)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := overlay.WriteAt([]byte{0x55, 0xaa}, 510); err != nil {
		t.Fatal(err)
	}
	defer release()
	s = get("")
	if isMenu(s) || !strings.Contains(s, "sanboot iscsi:") {
		t.Fatalf("a disk with a system must start:\n%s", s)
	}
	// It fails: the menu opens and stays open.
	failed := next(s)
	for i := 0; i < 3; i++ {
		if s = get(failed); !isMenu(s) {
			t.Fatalf("the failed disk was started again:\n%s", s)
		}
		failed = next(s)
	}
	// A choice made in the dashboard still starts from there.
	a.st.BootOne = map[string]string{mac: "inst"}
	if s = get(failed); isMenu(s) || !strings.Contains(s, "\nkernel ") {
		t.Fatalf("the chosen installer did not start:\n%s", s)
	}
	// So does newly remembering something else; only the failed one is skipped.
	a.st.Remember = map[string]string{mac: "inst"}
	if s = get(failed); isMenu(s) {
		t.Fatalf("the remembered image did not start:\n%s", s)
	}
	if s = get(next(s)); !isMenu(s) {
		t.Fatalf("a failed remembered image must lead to the menu, not to the disk:\n%s", s)
	}
	// Restarting the computer tries the usual target again.
	a.st.Remember = nil
	if s = get(""); isMenu(s) {
		t.Fatalf("a restart must start the disk:\n%s", s)
	}
}
