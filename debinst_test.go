package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeKO makes a minimal 64-bit ELF with just a .modinfo section.
func fakeKO(info map[string][]string) []byte {
	var mi []byte
	for k, vs := range info {
		for _, v := range vs {
			mi = append(mi, []byte(k+"="+v)...)
			mi = append(mi, 0)
		}
	}
	shstr := []byte("\x00.modinfo\x00.shstrtab\x00")
	var b bytes.Buffer
	hdr := make([]byte, 64)
	copy(hdr, "\x7fELF\x02\x01\x01")
	binary.LittleEndian.PutUint16(hdr[16:], 1)  // ET_REL
	binary.LittleEndian.PutUint16(hdr[18:], 62) // x86-64
	binary.LittleEndian.PutUint32(hdr[20:], 1)
	binary.LittleEndian.PutUint16(hdr[52:], 64)
	binary.LittleEndian.PutUint16(hdr[58:], 64) // shentsize
	binary.LittleEndian.PutUint16(hdr[60:], 3)  // shnum
	binary.LittleEndian.PutUint16(hdr[62:], 2)  // shstrndx
	miOff := 64
	strOff := miOff + len(mi)
	shOff := (strOff + len(shstr) + 7) &^ 7
	binary.LittleEndian.PutUint64(hdr[40:], uint64(shOff))
	b.Write(hdr)
	b.Write(mi)
	b.Write(shstr)
	for b.Len() < shOff {
		b.WriteByte(0)
	}
	sh := func(name, typ uint32, off, size int) {
		s := make([]byte, 64)
		binary.LittleEndian.PutUint32(s[0:], name)
		binary.LittleEndian.PutUint32(s[4:], typ)
		binary.LittleEndian.PutUint64(s[24:], uint64(off))
		binary.LittleEndian.PutUint64(s[32:], uint64(size))
		b.Write(s)
	}
	sh(0, 0, 0, 0)
	sh(1, 1, miOff, len(mi))
	sh(10, 3, strOff, len(shstr))
	return b.Bytes()
}

func fakeUdeb(mods map[string][]byte, abi string) []byte {
	var tb bytes.Buffer
	zw := gzip.NewWriter(&tb)
	tw := tar.NewWriter(zw)
	for n, d := range mods {
		tw.WriteHeader(&tar.Header{Name: "./lib/modules/" + abi + "/kernel/x/" + n + ".ko", Mode: 0o644, Size: int64(len(d)), Typeflag: tar.TypeReg})
		tw.Write(d)
	}
	tw.Close()
	zw.Close()
	var ar bytes.Buffer
	ar.WriteString("!<arch>\n")
	member := func(name string, data []byte) {
		fmt.Fprintf(&ar, "%-16s%-12d%-6d%-6d%-8s%-10d`\n", name, 0, 0, 0, "100644", len(data))
		ar.Write(data)
		if len(data)%2 == 1 {
			ar.WriteByte('\n')
		}
	}
	member("debian-binary", []byte("2.0\n"))
	member("data.tar.gz", tb.Bytes())
	return ar.Bytes()
}

func TestDebianDVDLayer(t *testing.T) {
	abi := "6.1.0-18-amd64"
	dir := filepath.Join(t.TempDir(), "debian")
	files := map[string][]byte{
		".disk/info":             []byte("Debian GNU/Linux 12.5.0 \"Bookworm\" - Official amd64 DVD Binary-1\n"),
		"install.amd/vmlinuz":    fakeBzImage(abi),
		"install.amd/initrd.gz":  []byte("i"),
		"dists/bookworm/Release": []byte("x"),
	}
	pool := "pool/main/l/linux/"
	files[pool+"nic-modules-"+abi+"-di_6.1.76-1_amd64.udeb"] = fakeUdeb(map[string][]byte{
		"e1000": fakeKO(map[string][]string{"depends": {"mii"}, "alias": {"pci:v00008086d0000100Esv*sd*bc*sc*i*"}}),
	}, abi)
	files[pool+"nic-shared-modules-"+abi+"-di_6.1.76-1_amd64.udeb"] = fakeUdeb(map[string][]byte{
		"mii": fakeKO(map[string][]string{"depends": {""}}),
	}, abi)
	files[pool+"nbd-modules-"+abi+"-di_6.1.76-1_amd64.udeb"] = fakeUdeb(map[string][]byte{
		"nbd": fakeKO(map[string][]string{"depends": {""}}),
	}, abi)
	files[pool+"cdrom-core-modules-"+abi+"-di_6.1.76-1_amd64.udeb"] = fakeUdeb(map[string][]byte{
		"isofs": fakeKO(nil),
	}, abi)
	files[pool+"fs-core-modules-"+abi+"-di_6.1.76-1_amd64.udeb"] = fakeUdeb(map[string][]byte{
		"loop": fakeKO(nil),
	}, abi)
	files[pool+"nic-modules-6.1.0-99-amd64-di_6.1.99-1_amd64.udeb"] = fakeUdeb(map[string][]byte{"other": fakeKO(nil)}, "6.1.0-99-amd64")
	for p, d := range files {
		fp := filepath.Join(dir, filepath.FromSlash(p))
		os.MkdirAll(filepath.Dir(fp), 0o755)
		os.WriteFile(fp, d, 0o644)
	}
	iso, err := openISO(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer iso.close()
	_, rc := detect(iso, "debian.iso")
	if rc.Mode != "linux" || !rc.DebLoop || rc.Kernel != "install.amd/vmlinuz" || !strings.Contains(rc.Args, "cdrom-detect/cdrom_device=/dev/nbd0") {
		t.Fatalf("recipe = %+v", rc)
	}
	if ok, _ := folderBootable(rc); ok {
		t.Fatal("a folder must not be accepted for the Debian installer")
	}
	gz, err := debBuild(iso, []byte("AGENT"))
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatal(err)
	}
	cpio, _ := io.ReadAll(zr)
	for _, want := range []string{"bootbeam/agent", "lib/debian-installer-startup.d/S39bootbeam", "bootbeam/mods/e1000.ko", "bootbeam/mods/mii.ko", "bootbeam/mods/nbd.ko"} {
		if !bytes.Contains(cpio, []byte(want)) {
			t.Errorf("layer lacks %s", want)
		}
	}
	// a directory entry named "lib" would replace the installer's /lib link
	for _, d := range []string{"lib", "usr", "usr/lib"} {
		if bytes.Contains(cpio, []byte("\x00"+d+"\x00")) || bytes.Contains(cpio, append([]byte(d), 0)) && bytes.Index(cpio, append([]byte(d), 0)) < 120 {
			t.Errorf("the layer has a directory entry for %s", d)
		}
	}
	if bytes.Contains(cpio, []byte("mods/other.ko")) {
		t.Error("modules of another kernel version were included")
	}
	i := bytes.Index(cpio, []byte("e1000\tmii\tpci:v00008086d0000100E"))
	if i < 0 {
		t.Error("index line for e1000 missing or wrong")
	}
	if !bytes.Contains(cpio, []byte("nbd\n")) {
		t.Error("base list lacks nbd")
	}
}

func fakeBzImage(abi string) []byte {
	b := make([]byte, 0x400)
	copy(b[0x202:], "HdrS")
	binary.LittleEndian.PutUint16(b[0x20e:], 0x100)
	copy(b[0x300:], abi+" (debian-kernel@lists.debian.org) #1 SMP")
	return b
}

func TestDebKernelVersion(t *testing.T) {
	b := make([]byte, 0x400)
	copy(b[0x202:], "HdrS")
	binary.LittleEndian.PutUint16(b[0x20e:], 0x100)
	copy(b[0x300:], "6.1.0-18-amd64 (debian-kernel@lists.debian.org) #1 SMP")
	if v := debKernelVersion(b); v != "6.1.0-18-amd64" {
		t.Fatalf("version %q", v)
	}
}

func TestKaliInstallerDetected(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "kali")
	abi := "6.12.0-kali1-amd64"
	for p, d := range map[string]string{
		".disk/info":                 "Kali GNU/Linux 2026.3rc2 \"Kali-last-snapshot\" - Official amd64 Installer\n",
		"install/vmlinuz":            string(fakeBzImage(abi)),
		"install/initrd.gz":          "i",
		"dists/kali-rolling/Release": "x",
		"pool/main/l/linux/nfs-modules-" + abi + "-di_1_amd64.udeb": string(fakeUdeb(map[string][]byte{"nfs": fakeKO(nil)}, abi)),
	} {
		fp := filepath.Join(dir, filepath.FromSlash(p))
		os.MkdirAll(filepath.Dir(fp), 0o755)
		os.WriteFile(fp, []byte(d), 0o644)
	}
	iso, err := openISO(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer iso.close()
	_, rc := detect(iso, "kali.iso")
	if !rc.DebLoop || rc.Kernel != "install/vmlinuz" {
		t.Fatalf("recipe = %+v", rc)
	}
}
