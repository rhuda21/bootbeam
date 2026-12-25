package main

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func TestProxmoxDetected(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Proxmox")
	writeTree(t, dir, map[string]string{
		".cd-info":                 "RELEASE='9.3'\nISORELEASE='1'\nISONAME='proxmox-ve'\nARCH='amd64'\nPRODUCT='pve'\nPRODUCTLONG='Proxmox VE'\n",
		"pve-base.squashfs":        "base",
		"pve-installer.squashfs":   "installer",
		"boot/linux26":             "kernel",
		"boot/initrd.img":          "initrd",
		".pve-cd-id.txt":           "01a212ae-abac-7db3-9d92-09149ac34b46",
		"boot/grub/grub.cfg":       "menuentry 'Proxmox VE' { linux /boot/linux26 ro }\n",
		"proxmox/packages":         "packages",
		"dists/trixie/pve/Release": "release",
	})
	iso, err := openISO(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer iso.close()
	name, rc := detect(iso, "proxmox-ve_9.3-1")
	if name != "Proxmox VE 9.3" {
		t.Fatalf("name = %q", name)
	}
	if rc.Mode != "linux" || !rc.PVE || rc.Distro != "Proxmox VE" || rc.Kernel != "boot/linux26" {
		t.Fatalf("recipe = %+v", rc)
	}
	if len(rc.Initrds) != 1 || rc.Initrds[0] != "boot/initrd.img" {
		t.Fatalf("initrds = %v", rc.Initrds)
	}
	for _, want := range []string{"ramdisk_size=16777216", "splash=silent", "initrd=initrd.img"} {
		if !strings.Contains(rc.Args, want) {
			t.Fatalf("args %q missing %q", rc.Args, want)
		}
	}
	if ok, why := folderBootable(rc); ok || !strings.Contains(why, "Proxmox") {
		t.Fatalf("folderBootable = %v, %q", ok, why)
	}
}

func TestProxmoxBootScript(t *testing.T) {
	im := &Image{
		ID: "pve", Name: "Proxmox VE 9.3", Mode: "linux", Distro: "Proxmox VE",
		PVE: true, Kernel: "boot/linux26", Initrds: []string{"boot/initrd.img"},
		Args: pveKernelArgs, Note: proxmoxNote, Size: 1808074752,
	}
	a := &App{
		dir: t.TempDir(), st: state{Images: []*Image{im}, Config: Config{AgentKey: "secret"}},
		subs: map[chan struct{}]bool{}, isos: map[string]*isoFS{},
	}
	base := "http://192.168.10.1:8080"
	var b strings.Builder
	if !a.writeImageBoot(&b, im, base) {
		t.Fatal("boot was not written")
	}
	boot := b.String()
	for _, want := range []string{
		"kernel " + base + "/f/pve/boot/linux26 ramdisk_size=16777216 rw quiet splash=silent initrd=initrd.img",
		"initrd " + base + "/pve/pve/initrd.img || goto failed",
		"initrd " + base + "/iso/pve.iso proxmox.iso || goto failed",
	} {
		if !strings.Contains(boot, want) {
			t.Fatalf("boot script missing %q:\n%s", want, boot)
		}
	}
	for _, unwanted := range []string{"/f/pve/boot/initrd.img", "systemd.wants=", "/hook/", "inst.repo="} {
		if strings.Contains(boot, unwanted) {
			t.Fatalf("boot script should not contain %q:\n%s", unwanted, boot)
		}
	}
	if ok, why := secureBootOK(im); ok || !strings.Contains(why, "Secure Boot") {
		t.Fatalf("PVE Secure Boot: ok=%v why=%q", ok, why)
	}
	if linuxAutoMethod(&Image{Mode: "linux", PVE: true, LinuxAuto: &LinuxUnattend{On: true}}) != "" {
		t.Fatal("Proxmox must not get generated Linux auto-install arguments")
	}
}

func TestProxmoxInitrdGzip(t *testing.T) {
	const payload = "Proxmox initrd cpio payload\n"
	var z bytes.Buffer
	zw, err := zstd.NewWriter(&z)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write([]byte(payload)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(t.TempDir(), "pve")
	writeTree(t, dir, map[string]string{"boot/initrd.img": z.String()})
	im := &Image{ID: "pve", Name: "Proxmox VE 9.3", Path: dir, Mode: "linux", PVE: true, Initrds: []string{"boot/initrd.img"}}
	a := &App{
		dir: t.TempDir(), st: state{Images: []*Image{im}},
		subs: map[chan struct{}]bool{}, isos: map[string]*isoFS{},
	}
	defer func() {
		for _, iso := range a.isos {
			iso.close()
		}
	}()

	rec := httptest.NewRecorder()
	a.hPVEInitrd(rec, httptest.NewRequest(http.MethodGet, "/pve/pve/initrd.img", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("Content-Type = %q", ct)
	}
	if n := rec.Header().Get("Content-Length"); n != strconv.Itoa(rec.Body.Len()) {
		t.Fatalf("Content-Length = %q for %d bytes; iPXE is very slow without it", n, rec.Body.Len())
	}
	gz, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != payload {
		t.Fatalf("decoded initrd = %q", got)
	}

	// An initrd that is already gzip or uncompressed is served unchanged.
	plain := filepath.Join(t.TempDir(), "plain")
	writeTree(t, plain, map[string]string{"boot/initrd.img": "plain cpio"})
	im.Path = plain
	for _, iso := range a.isos {
		iso.close()
	}
	a.isos = map[string]*isoFS{}
	rec = httptest.NewRecorder()
	a.hPVEInitrd(rec, httptest.NewRequest(http.MethodGet, "/pve/pve/initrd.img", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "plain cpio" {
		t.Fatalf("plain initrd: %d %q", rec.Code, rec.Body.String())
	}

	// Wrong path or non-Proxmox image.
	rec = httptest.NewRecorder()
	a.hPVEInitrd(rec, httptest.NewRequest(http.MethodGet, "/pve/pve/other", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("wrong file status = %d", rec.Code)
	}
	im.PVE = false
	rec = httptest.NewRecorder()
	a.hPVEInitrd(rec, httptest.NewRequest(http.MethodGet, "/pve/pve/initrd.img", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("non-PVE status = %d", rec.Code)
	}
}

func TestProxmoxLinuxAutoRejected(t *testing.T) {
	im := &Image{ID: "pve", Mode: "linux", PVE: true}
	a := newWindowsTestApp(t, im)
	rec := httptest.NewRecorder()
	a.hImage(rec, httptest.NewRequest(http.MethodPatch, "/api/images/pve", bytes.NewBufferString(`{"linuxAuto":{"on":true,"password":"x"}}`)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Proxmox") {
		t.Fatalf("status = %d, body %q", rec.Code, rec.Body.String())
	}
	if im.LinuxAuto != nil {
		t.Fatalf("LinuxAuto should not be saved: %+v", im.LinuxAuto)
	}
}

func TestProxmoxFolderRejected(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pve")
	writeTree(t, dir, map[string]string{
		".cd-info":               "RELEASE='9.3'\nARCH='amd64'\nPRODUCT='pve'\nPRODUCTLONG='Proxmox VE'\n",
		"pve-base.squashfs":      "base",
		"pve-installer.squashfs": "installer",
		"boot/linux26":           "kernel",
		"boot/initrd.img":        "initrd",
	})
	if err := os.WriteFile(filepath.Join(dir, "extra"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := newFolderApp(t)
	if _, err := a.addISO(dir, true); err == nil || !strings.Contains(err.Error(), "Proxmox") {
		t.Fatalf("err = %v", err)
	}
	if len(a.st.Images) != 0 {
		t.Fatal("nothing should have been added")
	}
}

func TestProxmoxNFSBoot(t *testing.T) {
	im := &Image{
		ID: "pve", Name: "Proxmox VE 9.3", Mode: "linux", PVE: true,
		Kernel: "boot/linux26", Initrds: []string{"boot/initrd.img"},
		Args: pveKernelArgs, NFSArgs: pveNFSArgs, UseNFS: true,
	}
	a := &App{dir: t.TempDir(), st: state{Images: []*Image{im}}, subs: map[chan struct{}]bool{}, isos: map[string]*isoFS{}, nfsActive: true}
	if !a.wantBuiltinNFS() {
		t.Fatal("a Proxmox image must start the NFS export")
	}
	var b strings.Builder
	a.writeImageBoot(&b, im, "http://192.168.10.1:8080")
	boot := b.String()
	for _, want := range []string{
		"bootbeam.nfsroot=192.168.10.1:/pve ", "bootbeam.mac=${net0/mac}", "rdinit=/bootbeam-pve-init",
		"/f/pve/boot/initrd.img || goto failed", "/hook/pve.cpio || goto failed",
	} {
		if !strings.Contains(boot, want) {
			t.Errorf("boot script missing %q:\n%s", want, boot)
		}
	}
	if strings.Contains(boot, "/iso/pve.iso") || strings.Contains(boot, "/pve/pve/initrd.img") {
		t.Errorf("NFS boot must not download the ISO or the gzip initrd:\n%s", boot)
	}

	// NFS turned off for the image, or the export not running: RAM boot.
	im.UseNFS = false
	b.Reset()
	a.writeImageBoot(&b, im, "http://192.168.10.1:8080")
	if boot := b.String(); !strings.Contains(boot, "proxmox.iso") || strings.Contains(boot, "rdinit=") {
		t.Errorf("RAM boot script:\n%s", boot)
	}
}

// Images saved without NFS arguments get them when Bootbeam starts.
func TestProxmoxNFSMigration(t *testing.T) {
	dir := t.TempDir()
	st := `{"images":[
	 {"id":"a","name":"Proxmox VE 9.3","mode":"linux","pve":true,"kernel":"boot/linux26","args":"x","useNfs":true,"nfsChoiceSet":true},
	 {"id":"b","name":"Proxmox VE 9.2","mode":"linux","pve":true,"kernel":"boot/linux26","args":"x","nfsChoiceSet":true}]}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(st), 0o644); err != nil {
		t.Fatal(err)
	}
	a, err := newApp(dir, "8080")
	if err != nil {
		t.Fatal(err)
	}
	for _, im := range a.st.Images {
		if im.NFSArgs != pveNFSArgs || im.Args != pveKernelArgs {
			t.Errorf("%s: NFSArgs = %q, Args = %q", im.ID, im.NFSArgs, im.Args)
		}
		if im.UseNFS != (im.ID == "a") {
			t.Errorf("%s: the saved NFS choice changed to %v", im.ID, im.UseNFS)
		}
	}
}

func gunzipAll(t *testing.T, b []byte) []byte {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestProxmoxHookArchive(t *testing.T) {
	b, err := buildPVEArchive([]cpioFile{{Name: "lib/modules/7-pve/kernel/net/sunrpc/sunrpc.ko", Mode: 0o100644, Data: []byte("S")}}, []byte("agent"))
	if err != nil {
		t.Fatal(err)
	}
	raw := gunzipAll(t, b)
	for _, want := range []string{"bootbeam-pve-init\x00", "bootbeam-agent-amd64\x00", "bootbeam/lib/modules/7-pve/kernel/net/sunrpc/sunrpc.ko\x00"} {
		if !bytes.Contains(raw, []byte(want)) {
			t.Errorf("archive has no %q", want)
		}
	}
	if _, err := buildPVEArchive(nil, nil); err == nil {
		t.Error("an archive without the helper cannot mount NFS and must be refused")
	}
}

func TestProxmoxModuleList(t *testing.T) {
	dep := "kernel/net/sunrpc/sunrpc.ko:\n" +
		"kernel/fs/nfs/nfs.ko: kernel/net/sunrpc/sunrpc.ko\n" +
		"kernel/fs/nfs/nfsv3.ko: kernel/fs/nfs/nfs.ko kernel/net/sunrpc/sunrpc.ko\n" +
		"kernel/drivers/ptp/ptp.ko:\n" +
		"kernel/drivers/net/ethernet/intel/e1000e/e1000e.ko: kernel/drivers/ptp/ptp.ko\n" +
		"kernel/drivers/net/vmxnet3/vmxnet3.ko:\n" +
		"kernel/drivers/net/wireless/ath/ath.ko:\n" +
		"kernel/sound/soundcore.ko:\n"
	got := strings.Join(pveModuleList(dep), " ")
	want := "kernel/net/sunrpc/sunrpc.ko kernel/fs/nfs/nfs.ko kernel/fs/nfs/nfsv3.ko kernel/drivers/ptp/ptp.ko kernel/drivers/net/ethernet/intel/e1000e/e1000e.ko kernel/drivers/net/vmxnet3/vmxnet3.ko"
	if got != want {
		t.Errorf("modules:\n got %s\nwant %s", got, want)
	}
}

// Set BOOTBEAM_PVE_ISO to a Proxmox VE ISO to check the modules in it.
func TestProxmoxModulesFromISO(t *testing.T) {
	p := os.Getenv("BOOTBEAM_PVE_ISO")
	if p == "" {
		t.Skip("BOOTBEAM_PVE_ISO is not set")
	}
	iso, err := openISO(p)
	if err != nil {
		t.Fatal(err)
	}
	defer iso.close()
	b, err := pveHookArchive(iso)
	if err != nil {
		t.Fatal(err)
	}
	raw := gunzipAll(t, b)
	t.Logf("layer: %d bytes, %d unpacked", len(b), len(raw))
	for _, m := range []string{"sunrpc.ko", "nfsv3.ko", "e1000.ko", "e1000e.ko", "vmxnet3.ko", "r8169.ko", "igc.ko", "modules.alias.bin"} {
		if !bytes.Contains(raw, []byte("/"+m+"\x00")) {
			t.Errorf("%s is missing", m)
		}
	}
}
