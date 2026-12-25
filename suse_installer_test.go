package main

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func suseTree(t *testing.T, drop ...string) string {
	t.Helper()
	files := map[string]string{
		".treeinfo":                 "[release]\nname = openSUSE Tumbleweed\n",
		"boot/x86_64/loader/linux":  "k",
		"boot/x86_64/loader/initrd": "i",
		"boot/x86_64/root":          "r",
		"boot/x86_64/common":        "c",
		"repodata/repomd.xml":       "x",
	}
	for _, d := range drop {
		delete(files, d)
	}
	src := filepath.Join(t.TempDir(), "suse")
	writeTree(t, src, files)
	return src
}

func detectTree(t *testing.T, src string) (string, Recipe) {
	t.Helper()
	iso, err := openISO(src)
	if err != nil {
		t.Fatal(err)
	}
	defer iso.close()
	return detect(iso, "disc")
}

func TestSUSEInstallerDetected(t *testing.T) {
	name, rc := detectTree(t, suseTree(t))
	if name != "openSUSE Tumbleweed installer" || rc.Distro != suseInstallerDistro || rc.Mode != "linux" || !rc.UseNFS || rc.SuseNFS {
		t.Errorf("%q: %+v", name, rc)
	}
	if name, _ := detectTree(t, suseTree(t, ".treeinfo")); name != "disc" && name != "suse" {
		t.Errorf("without .treeinfo the name = %q", name)
	}
	// Media without packages cannot be the install source.
	if _, rc := detectTree(t, suseTree(t, "repodata/repomd.xml")); rc.Distro == suseInstallerDistro {
		t.Error("media without a repository was taken for a full installer")
	}
}

// The installer takes its files from install=, over NFS or HTTP, and must not
// get the remote helper or an answer file made for another installer.
func TestSUSEInstallerBootScript(t *testing.T) {
	im := &Image{ID: "su", Name: "openSUSE", Distro: suseInstallerDistro, Mode: "linux",
		Kernel: "boot/x86_64/loader/linux", Initrds: []string{"boot/x86_64/loader/initrd"},
		Args: suseInstallerArgs, NFSArgs: suseInstallerNFSArgs, UseNFS: true,
		LinuxAuto: &LinuxUnattend{On: true}}
	a := newWindowsTestApp(t, im)
	a.st.Config.AgentKey = "k3y"
	for nfs, want := range map[bool]string{
		true:  "install=nfs://10.0.0.1/su ",
		false: "install=http://10.0.0.1:8080/f/su/ ",
	} {
		a.nfsActive = nfs
		var b strings.Builder
		a.writeImageBoot(&b, im, "http://10.0.0.1:8080")
		s := b.String()
		if !strings.Contains(s, want) {
			t.Errorf("nfs=%v: missing %q in\n%s", nfs, want, s)
		}
		for _, bad := range []string{"systemd.", "k3y", "/hook/", "autoinstall", "{"} {
			if strings.Contains(s, bad) {
				t.Errorf("nfs=%v: unexpected %q in\n%s", nfs, bad, s)
			}
		}
	}
	if err := validateLinuxUnattend(im, &LinuxUnattend{On: true}); err == nil {
		t.Error("automatic install should be refused")
	}
}

// Set BOOTBEAM_SUSE_ISO to an openSUSE DVD to check a real one.
func TestSUSEInstallerRealISO(t *testing.T) {
	p := os.Getenv("BOOTBEAM_SUSE_ISO")
	if p == "" {
		t.Skip("BOOTBEAM_SUSE_ISO is not set")
	}
	if name, rc := detectTree(t, p); rc.Distro != suseInstallerDistro {
		t.Errorf("%s detected as %q %+v", p, name, rc)
	}
	iso, err := openISO(p)
	if err != nil {
		t.Fatal(err)
	}
	defer iso.close()
	// repomd.xml lists the index files, whose names are over 128 characters.
	refs := regexp.MustCompile(`href="(repodata/[^"]+)"`).FindAllStringSubmatch(iso.readFile("repodata/repomd.xml", 1<<20), -1)
	if len(refs) == 0 {
		t.Fatal("repomd.xml lists no files")
	}
	for _, r := range refs {
		if _, ok := iso.lookup(r[1]); !ok {
			t.Errorf("%s is missing", r[1])
		}
	}
}

// A long name continues outside its directory record.
func TestRockRidgeContinuedName(t *testing.T) {
	first, rest := strings.Repeat("a", 120), strings.Repeat("b", 60)+"-primary.xml.zst"
	disc := make([]byte, 3*isoSector)
	copy(disc[2*isoSector+40:], append([]byte{'N', 'M', byte(5 + len(rest)), 1, 0}, rest...))
	ce := make([]byte, 28)
	copy(ce, []byte{'C', 'E', 28, 1})
	binary.LittleEndian.PutUint32(ce[4:], 2)
	binary.LittleEndian.PutUint32(ce[12:], 40)
	binary.LittleEndian.PutUint32(ce[20:], uint32(5+len(rest)))
	rec := append([]byte{'N', 'M', byte(5 + len(first)), 1, 1}, first...)
	rec = append(rec, ce...)

	p := filepath.Join(t.TempDir(), "disc")
	if err := os.WriteFile(p, disc, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	iso := &isoFS{f: f}
	if got := iso.rrName(rec, 0); got != first+rest {
		t.Errorf("name = %q", got)
	}
	// A continuation that points at itself must end.
	copy(disc[2*isoSector+40:], ce)
	if err := os.WriteFile(p, disc, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := iso.rrName(rec, 0); got != first {
		t.Errorf("looping continuation = %q", got)
	}
}

// Paths longer than an NFSv3 file handle must still open, also after a restart.
func TestNFSHandleForLongPath(t *testing.T) {
	long := "noarch/" + strings.Repeat("package-", 14) + "1.noarch.rpm"
	src := filepath.Join(t.TempDir(), "repo")
	writeTree(t, src, map[string]string{long: "rpm", "media.1/media": "m"})
	im := &Image{ID: "suse", Mode: "linux", Path: src, Folder: true}
	a := newWindowsTestApp(t, im)
	a.isos = map[string]*isoFS{}
	t.Cleanup(func() {
		for _, i := range a.isos {
			i.close()
		}
	})
	s := &nfsServer{a: a}
	for _, p := range []string{long, "media.1/media", ""} {
		fh := s.makeFH("suse", p)
		if len(fh) == 0 || len(fh) > nfs3FHSmax {
			t.Fatalf("%q: handle of %d bytes", p, len(fh))
		}
		for name, srv := range map[string]*nfsServer{"same": s, "restarted": {a: a}} {
			got, st := srv.resolve(&xdrIn{b: new(xdr).opaque(fh).b})
			if st != nfs3OK || got.path != p {
				t.Errorf("%s server: %q resolved to %q, status %d", name, p, got.path, st)
			}
		}
	}
	// The top folder leads to the images, and the export list is unchanged.
	b, _ := s.mountCall(3, 1, &xdrIn{b: new(xdr).str("/").b}, "10.0.0.2")
	in := &xdrIn{b: b}
	if in.u32() != 0 {
		t.Fatal("the top folder cannot be mounted")
	}
	root := in.opaque()
	b, _ = s.nfsCall(3, &xdrIn{b: new(xdr).opaque(root).str("suse").b}, "10.0.0.2", 0)
	in = &xdrIn{b: b}
	if in.u32() != nfs3OK || string(in.opaque()) != string(s.makeFH("suse", "")) {
		t.Error("the top folder does not lead to the image")
	}
	for _, proc := range []uint32{1, 17, 18, 19, 20} {
		b, ok := s.nfsCall(proc, &xdrIn{b: new(xdr).opaque(root).u64(0).u64(0).u32(4096).u32(4096).b}, "10.0.0.2", 32<<10)
		if !ok || (&xdrIn{b: b}).u32() != nfs3OK {
			t.Errorf("procedure %d fails on the top folder", proc)
		}
	}
	unknown := append([]byte("H1/suse/"), 1, 2, 3, 4, 5, 6, 7, 8)
	if _, st := s.resolve(&xdrIn{b: new(xdr).opaque(unknown).b}); st != nfs3ErrStale {
		t.Errorf("unknown handle: status %d", st)
	}
}

func TestNFSFailureHasAttributesField(t *testing.T) {
	fail := new(xdr).u32(nfs3ErrNoEnt).b
	if n := len(nfsFailure(3, fail)); n != 8 {
		t.Errorf("failed LOOKUP reply is %d bytes, want 8", n)
	}
	if n := len(nfsFailure(1, fail)); n != 4 {
		t.Errorf("failed GETATTR reply is %d bytes, want 4", n)
	}
}
