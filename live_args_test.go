package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// live-boot reads ip= as a static address, so ip=dhcp breaks Clonezilla and
// GParted Live. New images must not get it and saved ones must lose it.
func TestLiveBootHasNoIPArgument(t *testing.T) {
	src := filepath.Join(t.TempDir(), "live")
	writeTree(t, src, map[string]string{
		"live/vmlinuz": "k", "live/initrd.img": "i", "live/filesystem.squashfs": "s",
	})
	iso, err := openISO(src)
	if err != nil {
		t.Fatal(err)
	}
	defer iso.close()
	_, rc := detect(iso, "clonezilla-live")
	for _, v := range []string{rc.Args, rc.NFSArgs} {
		if !strings.Contains(v, "boot=live") || strings.Contains(v, "ip=") {
			t.Errorf("live-boot arguments = %q", v)
		}
	}

	dir := t.TempDir()
	st := `{"images":[
	 {"id":"l","name":"Q4OS","mode":"linux","kernel":"live/vmlinuz","args":"boot=live components fetch={FILES}live/filesystem.squashfs ip=dhcp","nfsArgs":"boot=live components netboot=nfs nfsroot={NFSHOST}:{NFSEXPORT} ip=dhcp"},
	 {"id":"s","name":"Static","mode":"linux","kernel":"live/vmlinuz","args":"boot=live ip=eth0:10.0.0.5:255.255.255.0","nfsArgs":"boot=live ip=eth0:10.0.0.5:255.255.255.0"},
	 {"id":"u","name":"Ubuntu","mode":"linux","kernel":"casper/vmlinuz","args":"boot=casper ip=dhcp ---","nfsArgs":"boot=casper netboot=nfs ip=dhcp ---"}]}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(st), 0o644); err != nil {
		t.Fatal(err)
	}
	a, err := newApp(dir, "8080")
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]*Image{}
	for _, im := range a.st.Images {
		by[im.ID] = im
	}
	if v := by["l"]; v.NFSArgs != liveNFSArgs || v.Args != "boot=live components fetch={FILES}live/filesystem.squashfs" {
		t.Errorf("saved live image: %q / %q", v.Args, v.NFSArgs)
	}
	if v := by["s"].NFSArgs; !strings.Contains(v, "ip=eth0:10.0.0.5") {
		t.Errorf("a static address must be kept: %q", v)
	}
	if v := by["u"].NFSArgs; !strings.Contains(v, "ip=dhcp") {
		t.Errorf("casper still needs ip=dhcp: %q", v)
	}
}
