package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func bootScript(t *testing.T, name string, rc Recipe) string {
	t.Helper()
	im := &Image{ID: "im", Name: name, Distro: rc.Distro, Mode: rc.Mode, Kernel: rc.Kernel, Initrds: rc.Initrds,
		Args: rc.Args, NFSArgs: rc.NFSArgs, UseNFS: rc.UseNFS, NixLoop: rc.NixLoop}
	if err := validateLinuxUnattend(im, &LinuxUnattend{On: true}); err == nil {
		t.Error("automatic install should be refused")
	}
	a := newWindowsTestApp(t, im)
	a.st.Config.AgentKey = "k3y"
	a.nfsActive = true
	var b strings.Builder
	a.writeImageBoot(&b, im, "http://10.0.0.1:8080")
	return b.String()
}

func TestSlaxDetectedAndBoots(t *testing.T) {
	src := filepath.Join(t.TempDir(), "slax")
	writeTree(t, src, map[string]string{"slax/boot/vmlinuz": "k", "slax/boot/initrfs.img": "i", "slax/modules/01-core.sb": "s"})
	name, rc := detectTree(t, src)
	if name != "Slax" || rc.Distro != slaxDistro || rc.Mode != "linux" {
		t.Fatalf("%q: %+v", name, rc)
	}
	if ok, _ := folderBootable(rc); ok {
		t.Error("a folder has no ISO file to read")
	}
	s := bootScript(t, name, rc)
	for _, want := range []string{"/f/im/slax/boot/initrfs.img", "/hook/im.cpio", "from=http://10.0.0.1:8080/iso/im.iso", "BOOTIF=01-${net0/mac:hexhyp}"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in\n%s", want, s)
		}
	}
	if strings.Contains(s, "perchdir") { // would save changes on local disks
		t.Errorf("unexpected perchdir in\n%s", s)
	}
}

func TestPuppyDetectedAndBoots(t *testing.T) {
	files := map[string]string{
		"vmlinuz": "k", "initrd.gz": "i", "ucode.cpio": "u", "puppy_dpupt64w_2606.sfs": "s", "zdrv_dpupt64w_2606.sfs": "z",
		"DISTRO_SPECS": "#One or more words\nDISTRO_NAME=\"TrixiePup64Wayland\"\nDISTRO_VERSION=2606\nDISTRO_FILE_PREFIX=dpupt64w\n",
	}
	src := filepath.Join(t.TempDir(), "puppy")
	writeTree(t, src, files)
	name, rc := detectTree(t, src)
	if name != "TrixiePup64Wayland 2606" || rc.Distro != puppyDistro || rc.Mode != "linux" || !rc.NixLoop || !rc.UseNFS {
		t.Fatalf("%q: %+v", name, rc)
	}
	if ok, _ := folderBootable(rc); ok {
		t.Error("a folder has no ISO file to attach")
	}
	s := bootScript(t, name, rc)
	for _, want := range []string{"/f/im/ucode.cpio", "/f/im/initrd.gz", "/hook/im.cpio", "bootbeam.nfsroot=10.0.0.1:/im", "bootbeam.dns=${net0/dns}"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in\n%s", want, s)
		}
	}
	for _, bad := range []string{"fsck", "systemd.", "k3y"} {
		if strings.Contains(s, bad) {
			t.Errorf("unexpected %q in\n%s", bad, s)
		}
	}

	delete(files, "zdrv_dpupt64w_2606.sfs")
	src = filepath.Join(t.TempDir(), "old")
	writeTree(t, src, files)
	if _, rc := detectTree(t, src); rc.Mode != "none" {
		t.Errorf("without a driver file it cannot boot: %+v", rc)
	}
}

func TestPuppyLayer(t *testing.T) {
	b, err := buildPuppyArchive([]cpioFile{{Name: "lib/modules/6/x.ko", Mode: 0o100644, Data: []byte("m")}}, []byte("agent"))
	if err != nil {
		t.Fatal(err)
	}
	s := gunzipLayer(t, b)
	for _, want := range []string{"BOOT_SPECS", "bootbeam/agent", "lib/modules/6/x.ko"} {
		if !strings.Contains(s, want) {
			t.Errorf("%s is not in the layer", want)
		}
	}
	// The init sources the script, so an exit would stop the whole boot.
	script, _ := hookFS.ReadFile("hook/puppy-boot-specs")
	for _, ln := range strings.Split(string(script), "\n") {
		if strings.HasPrefix(strings.TrimSpace(ln), "exit") {
			t.Error("the script must not exit")
		}
	}
	if bytes.Contains(script, []byte("\r")) {
		t.Error("the script has Windows line endings")
	}
}

// Set BOOTBEAM_PUPPY_ISO to a Puppy Linux ISO to check a real one.
func TestPuppyRealISO(t *testing.T) {
	p := os.Getenv("BOOTBEAM_PUPPY_ISO")
	if p == "" {
		t.Skip("BOOTBEAM_PUPPY_ISO is not set")
	}
	iso, err := openISO(p)
	if err != nil {
		t.Fatal(err)
	}
	defer iso.close()
	b, err := puppyHookArchive(iso)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("layer: %d MB", len(b)>>20)
	s := gunzipLayer(t, b)
	for _, want := range []string{"/nfsv3.ko", "/sunrpc.ko", "/e1000.ko", "/vmxnet3.ko", "/r8169.ko", "/modules.dep\x00", "/modules.alias\x00"} {
		if !strings.Contains(s, want) {
			t.Errorf("%q is not in the layer", want)
		}
	}
}

func TestCpioFind(t *testing.T) {
	b := cpioNewc([]cpioFile{{Name: "a", Data: []byte("12345")}, {Name: "lib/x", Data: []byte("yes")}})
	if d, ok := cpioFind(b, "lib/x"); !ok || string(d) != "yes" {
		t.Errorf("%q %v", d, ok)
	}
	for _, bad := range [][]byte{b, b[:130], nil} {
		if _, ok := cpioFind(bad, "none"); ok {
			t.Error("found a file that is not there")
		}
	}
}

// Set BOOTBEAM_SLAX_ISO to a Slax ISO to check a real one.
func TestSlaxRealISO(t *testing.T) {
	p := os.Getenv("BOOTBEAM_SLAX_ISO")
	if p == "" {
		t.Skip("BOOTBEAM_SLAX_ISO is not set")
	}
	iso, err := openISO(p)
	if err != nil {
		t.Fatal(err)
	}
	defer iso.close()
	b, err := slaxHookArchive(iso)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("layer: %d KB", len(b)>>10)
	if out := os.Getenv("BOOTBEAM_SLAX_OUT"); out != "" {
		os.WriteFile(out, []byte(gunzipLayer(t, b)), 0o644)
	}
	s := gunzipLayer(t, b)
	for _, want := range []string{"/virtio_net.ko", "/net_failover.ko", "/failover.ko", "/vmxnet3.ko", "/hv_netvsc.ko", "/modules.dep\x00", "/e1000.ko:"} {
		if !strings.Contains(s, want) {
			t.Errorf("%q is not in the layer", want)
		}
	}
}

func TestPuppyCopyToRAMSetting(t *testing.T) {
	im := &Image{ID: "pup", Name: "Puppy", Distro: puppyDistro, Mode: "linux", Kernel: "vmlinuz", Initrds: []string{"initrd.gz"},
		Args: puppyArgs, NFSArgs: puppyArgs + " " + nixNFSArgs, UseNFS: true, NixLoop: true}
	other := &Image{ID: "other", Name: "Slax", Distro: slaxDistro, Mode: "linux"}
	a := newWindowsTestApp(t, im, other)
	a.nfsActive = true
	patch := func(id, body string) int {
		rec := httptest.NewRecorder()
		a.hImage(rec, httptest.NewRequest(http.MethodPatch, "/api/images/"+id, strings.NewReader(body)))
		return rec.Code
	}
	nocopy := func() bool {
		var b strings.Builder
		a.writeImageBoot(&b, im, "http://10.0.0.1:8080")
		return strings.Contains(b.String(), " pfix=nocopy")
	}
	if nocopy() {
		t.Error("Puppy should copy into RAM unless told otherwise")
	}
	if c := patch("pup", `{"noRamCopy":true}`); c != http.StatusOK || !nocopy() {
		t.Errorf("turning the copy off: status %d", c)
	}
	if c := patch("pup", `{"noRamCopy":false}`); c != http.StatusOK || nocopy() {
		t.Errorf("turning the copy on: status %d", c)
	}
	if c := patch("other", `{"noRamCopy":true}`); c != http.StatusBadRequest || other.NoRAMCopy {
		t.Errorf("another system: status %d", c)
	}
}
