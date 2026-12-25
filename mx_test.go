package main

import (
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const mxGrub = `set timeout=60
menuentry " MX (sysvinit)" "$kernel" --id=linux {
linux /antiX/${kernel} quiet splasht nosplash $@ init=/lib/sysvinit/init
initrd /antiX/${initrd}.gz
}
menuentry " MX (systemd)" { linux /antiX/${kernel} quiet init=/lib/systemd/systemd }
`

func TestMXDetectedAndBoots(t *testing.T) {
	src := filepath.Join(t.TempDir(), "mx")
	writeTree(t, src, map[string]string{
		"version": "MX-25.4_Xfce_x64 Infinity December 20, 2026\n", "boot/grub/grub.cfg": mxGrub,
		mxKernel: "k", mxInitrd: "i", mxLinux: "s",
	})
	name, rc := detectTree(t, src)
	if name != "MX Linux 25.4 Xfce" || rc.Distro != mxDistro || rc.Mode != "linux" || !rc.NixLoop || !rc.UseNFS {
		t.Fatalf("%q: %+v", name, rc)
	}
	if rc.Args != "quiet splasht nosplash init=/lib/sysvinit/init" {
		t.Errorf("arguments = %q", rc.Args)
	}
	if ok, _ := folderBootable(rc); ok {
		t.Error("a folder has no ISO file to attach")
	}

	im := &Image{ID: "mx", Name: name, Distro: rc.Distro, Mode: rc.Mode, Kernel: rc.Kernel, Initrds: rc.Initrds,
		Args: rc.Args, NFSArgs: rc.NFSArgs, UseNFS: true, NixLoop: true, LinuxAuto: &LinuxUnattend{On: true}}
	a := newWindowsTestApp(t, im)
	a.st.Config.AgentKey = "k3y"
	a.nfsActive = true
	var b strings.Builder
	a.writeImageBoot(&b, im, "http://10.0.0.1:8080")
	s := b.String()
	for _, want := range []string{"/f/mx/antiX/initrd.gz", "/hook/mx.cpio", "bootbeam.nfsroot=10.0.0.1:/mx", "init=/lib/sysvinit/init"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in\n%s", want, s)
		}
	}
	// rdinit= could be copied to an installed system and stop it from booting.
	for _, bad := range []string{"rdinit=", "systemd.", "k3y", "autoinstall", "cloud"} {
		if strings.Contains(s, bad) {
			t.Errorf("unexpected %q in\n%s", bad, s)
		}
	}
	if err := validateLinuxUnattend(im, &LinuxUnattend{On: true}); err == nil {
		t.Error("automatic install should be refused")
	}
}

func gunzipLayer(t *testing.T, b []byte) string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestMXLayer(t *testing.T) {
	b, err := buildMXArchive([]cpioFile{{Name: "lib/modules/6/x.ko", Mode: 0o100644, Data: []byte("m")}}, []byte("agent"))
	if err != nil {
		t.Fatal(err)
	}
	s := gunzipLayer(t, b)
	for _, want := range []string{"live/custom/MX/3.sh", "live/custom/antiX/3.sh", "bootbeam/agent", "bootbeam/lib/modules/6/x.ko"} {
		if !strings.Contains(s, want) {
			t.Errorf("%s is not in the layer", want)
		}
	}
	// The init sources the script, so an exit would stop the whole boot.
	script, _ := hookFS.ReadFile("hook/mx-3.sh")
	for _, ln := range strings.Split(string(script), "\n") {
		if strings.HasPrefix(strings.TrimSpace(ln), "exit") {
			t.Error("the script must not exit")
		}
	}
	if bytes.Contains(script, []byte("\r")) {
		t.Error("the script has Windows line endings")
	}
}

// Set BOOTBEAM_MX_ISO to an MX Linux or antiX ISO to check a real one.
func TestMXRealISO(t *testing.T) {
	p := os.Getenv("BOOTBEAM_MX_ISO")
	if p == "" {
		t.Skip("BOOTBEAM_MX_ISO is not set")
	}
	iso, err := openISO(p)
	if err != nil {
		t.Fatal(err)
	}
	defer iso.close()
	b, err := mxHookArchive(iso)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("layer: %d MB", len(b)>>20)
	s := gunzipLayer(t, b)
	for _, want := range []string{"/nfsv3.ko", "/sunrpc.ko", "/e1000.ko", "/vmxnet3.ko", "/r8169.ko", "modules.dep.bin"} {
		if !strings.Contains(s, want) {
			t.Errorf("%s is not in the layer", want)
		}
	}
}
