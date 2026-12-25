package main

import (
	"bytes"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const nixGrubSample = `set timeout=10
menuentry "NixOS Installer / Live (Linux LTS)" --class installer {
  # Fallback to the default entry
  linux /boot//nix/store/5p1y7b3x4y0xybp98464xh9ah00ix0mx-linux-6.18.68/bzImage ${isoboot} init=/nix/store/rjfzk6pdk9vvwscbrk6phfjmvnmdpgpd-nixos-system-nixos-26.11/init nohibernate root=fstab splash loglevel=4 lsm=landlock,yama,bpf
  initrd /boot//nix/store/9g0b6xq4l9d6r0jzv1p8yn5v1l3mhk4s-initrd-linux-6.18.68/initrd
}
menuentry "second" {
  linux /boot//nix/store/m0s3d233kd4i91kpnzfp5xs56plvcks7-linux-7.3.9/bzImage ${isoboot} init=/nix/store/x/init root=fstab
  initrd /boot//nix/store/aaaa-initrd-linux-7.3.9/initrd
}
`

func TestParseNixGrub(t *testing.T) {
	nx, ok := parseNixGrub(nixGrubSample, nil)
	if !ok {
		t.Fatal("not parsed")
	}
	if nx.kernel != "boot/nix/store/5p1y7b3x4y0xybp98464xh9ah00ix0mx-linux-6.18.68/bzImage" {
		t.Fatalf("kernel %q", nx.kernel)
	}
	if nx.initrd != "boot/nix/store/9g0b6xq4l9d6r0jzv1p8yn5v1l3mhk4s-initrd-linux-6.18.68/initrd" {
		t.Fatalf("initrd %q", nx.initrd)
	}
	if nx.version != "6.18.68" {
		t.Fatalf("version %q", nx.version)
	}
	want := "init=/nix/store/rjfzk6pdk9vvwscbrk6phfjmvnmdpgpd-nixos-system-nixos-26.11/init nohibernate root=fstab loglevel=4 lsm=landlock,yama,bpf"
	if nx.args != want {
		t.Fatalf("args %q", nx.args)
	}
	if _, ok := parseNixGrub("set timeout=5\n", nil); ok {
		t.Fatal("empty config accepted")
	}
}

func TestNixDepOrder(t *testing.T) {
	dep := `kernel/net/sunrpc/sunrpc.ko.xz:
kernel/fs/nfs_common/grace.ko.xz:
kernel/fs/lockd/lockd.ko.xz: kernel/net/sunrpc/sunrpc.ko.xz kernel/fs/nfs_common/grace.ko.xz
kernel/fs/nfs_common/nfs_acl.ko.xz: kernel/net/sunrpc/sunrpc.ko.xz
kernel/fs/netfs/netfs.ko.xz:
kernel/fs/nfs/nfs.ko.xz: kernel/fs/lockd/lockd.ko.xz kernel/fs/nfs_common/nfs_acl.ko.xz kernel/net/sunrpc/sunrpc.ko.xz kernel/fs/netfs/netfs.ko.xz kernel/fs/nfs_common/grace.ko.xz
kernel/fs/nfs/nfsv3.ko.xz: kernel/fs/nfs/nfs.ko.xz kernel/fs/lockd/lockd.ko.xz kernel/fs/nfs_common/nfs_acl.ko.xz kernel/net/sunrpc/sunrpc.ko.xz kernel/fs/netfs/netfs.ko.xz kernel/fs/nfs_common/grace.ko.xz
kernel/drivers/other.ko.xz:
`
	got := nixDepOrder(dep, []string{"nfsv3"})
	pos := map[string]int{}
	for i, p := range got {
		pos[modBase(p)] = i
	}
	if len(got) != 7 {
		t.Fatalf("got %d modules: %v", len(got), got)
	}
	for mod, needs := range map[string][]string{
		"nfsv3":   {"nfs"},
		"nfs":     {"lockd", "nfs_acl", "sunrpc", "netfs", "grace"},
		"lockd":   {"sunrpc", "grace"},
		"nfs_acl": {"sunrpc"},
	} {
		for _, n := range needs {
			if pos[n] >= pos[mod] {
				t.Errorf("%s is loaded before its dependency %s: %v", mod, n, got)
			}
		}
	}
	if _, ok := pos["other"]; ok {
		t.Error("an unrelated module was included")
	}
}

// buildNixSquash makes a squashfs like nix-store.squashfs: store paths at the
// top, one of them a kernel modules directory.
func buildNixSquash(t *testing.T, withDep bool) string {
	t.Helper()
	tool, err := exec.LookPath("mksquashfs")
	if err != nil {
		t.Skip("mksquashfs is not installed")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	base := filepath.Join(src, "70xcf692g6k1biivcyr9xp071l041vnd-linux-6.18.68-modules", "lib", "modules", "6.18.68")
	put := func(rel, data string) {
		p := filepath.Join(base, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for rel := range map[string]bool{
		"kernel/net/sunrpc/sunrpc.ko.xz": true, "kernel/fs/nfs_common/grace.ko.xz": true,
		"kernel/fs/lockd/lockd.ko.xz": true, "kernel/fs/nfs_common/nfs_acl.ko.xz": true,
		"kernel/fs/netfs/netfs.ko.xz": true, "kernel/fs/nfs/nfs.ko.xz": true, "kernel/fs/nfs/nfsv3.ko.xz": true,
		"kernel/drivers/net/dummy.ko.xz": true,
	} {
		put(rel, "module:"+rel)
	}
	if withDep {
		put("modules.dep", `kernel/net/sunrpc/sunrpc.ko.xz:
kernel/fs/nfs_common/grace.ko.xz:
kernel/fs/lockd/lockd.ko.xz: kernel/net/sunrpc/sunrpc.ko.xz kernel/fs/nfs_common/grace.ko.xz
kernel/fs/nfs_common/nfs_acl.ko.xz: kernel/net/sunrpc/sunrpc.ko.xz
kernel/fs/netfs/netfs.ko.xz:
kernel/fs/nfs/nfs.ko.xz: kernel/fs/lockd/lockd.ko.xz kernel/fs/nfs_common/nfs_acl.ko.xz kernel/net/sunrpc/sunrpc.ko.xz kernel/fs/netfs/netfs.ko.xz kernel/fs/nfs_common/grace.ko.xz
kernel/fs/nfs/nfsv3.ko.xz: kernel/fs/nfs/nfs.ko.xz kernel/fs/lockd/lockd.ko.xz kernel/fs/nfs_common/nfs_acl.ko.xz kernel/net/sunrpc/sunrpc.ko.xz kernel/fs/netfs/netfs.ko.xz kernel/fs/nfs_common/grace.ko.xz
`)
	}
	// another kernel's modules and an unrelated store path
	os.MkdirAll(filepath.Join(src, "cq8ypbs1mjxzh9ym1s5m16jxk7pw4kfr-linux-7.3.9-modules", "lib", "modules", "7.3.9"), 0o755)
	os.MkdirAll(filepath.Join(src, "abc-bash-5.2"), 0o755)
	img := filepath.Join(dir, "nix-store.squashfs")
	if out, err := exec.Command(tool, src, img, "-comp", "zstd", "-noappend", "-quiet", "-no-progress").CombinedOutput(); err != nil {
		t.Skipf("mksquashfs: %v %s", err, out)
	}
	return img
}

func TestNixModules(t *testing.T) {
	for _, withDep := range []bool{true, false} {
		t.Run(fmt.Sprintf("modules.dep=%v", withDep), func(t *testing.T) {
			img := buildNixSquash(t, withDep)
			f, _ := os.Open(img)
			defer f.Close()
			st, _ := f.Stat()
			sq, err := openSquashFS(f, st.Size())
			if err != nil {
				t.Fatal(err)
			}
			mods, err := nixModules(sq, "6.18.68")
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			pos := map[string]int{}
			for i, m := range mods {
				names = append(names, m.name)
				pos[m.name] = i
				if string(m.data) == "" || !strings.HasPrefix(string(m.data), "module:") {
					t.Errorf("%s has wrong data %q", m.name, m.data)
				}
			}
			if len(mods) != 7 {
				t.Fatalf("modules %v", names)
			}
			for _, pair := range [][2]string{{"sunrpc", "lockd"}, {"grace", "lockd"}, {"lockd", "nfs"}, {"netfs", "nfs"}, {"nfs_acl", "nfs"}, {"nfs", "nfsv3"}} {
				if pos[pair[0]] > pos[pair[1]] {
					t.Errorf("%s must load before %s: %v", pair[0], pair[1], names)
				}
			}
			if _, err := nixModules(sq, "1.2.3"); err == nil {
				t.Error("an unknown kernel version was accepted")
			}
		})
	}
}

// readCpio lists a newc archive: name -> (mode, data).
func readCpio(t *testing.T, b []byte) (names []string, modes map[string]uint32, data map[string][]byte) {
	modes, data = map[string]uint32{}, map[string][]byte{}
	off := 0
	hex := func(s string) uint32 { v, _ := strconv.ParseUint(s, 16, 32); return uint32(v) }
	for {
		if string(b[off:off+6]) != "070701" {
			t.Fatalf("bad magic at %d", off)
		}
		mode := hex(string(b[off+14 : off+22]))
		size := int(hex(string(b[off+54 : off+62])))
		nl := int(hex(string(b[off+94 : off+102])))
		name := string(b[off+110 : off+110+nl-1])
		off += 110 + nl
		off = (off + 3) &^ 3
		d := b[off : off+size]
		off += size
		off = (off + 3) &^ 3
		if name == "TRAILER!!!" {
			return
		}
		names = append(names, name)
		modes[name] = mode
		data[name] = d
	}
}

func TestBuildNixArchive(t *testing.T) {
	mods := []nixModule{{name: "sunrpc", file: "sunrpc.ko.xz", data: []byte("A")}, {name: "nfs", file: "nfs.ko.xz", data: []byte("BB")}}
	names, modes, data := readCpio(t, buildNixArchive(mods, []byte("AGENT")))
	idx := map[string]int{}
	for i, n := range names {
		idx[n] = i
	}
	for _, f := range []string{"bootbeam/agent", "bootbeam/mods/00-sunrpc.ko.xz", "bootbeam/mods/01-nfs.ko.xz",
		"etc/systemd/system.control/bootbeam-live.service", "etc/systemd/system.control/sysinit.target.d/10-bootbeam.conf"} {
		i, ok := idx[f]
		if !ok {
			t.Fatalf("%s missing from %v", f, names)
		}
		// every parent directory must be listed before the file
		for p := f; strings.Contains(p, "/"); {
			p = p[:strings.LastIndex(p, "/")]
			j, ok := idx[p]
			if !ok || j > i || modes[p]&0o170000 != 0o040000 {
				t.Errorf("parent %s of %s missing or late", p, f)
			}
		}
	}
	if string(data["bootbeam/agent"]) != "AGENT" || modes["bootbeam/agent"]&0o111 == 0 {
		t.Error("agent entry wrong")
	}
	if !bytes.Contains(data["etc/systemd/system.control/bootbeam-live.service"], []byte("ExecStart=/bootbeam/agent nixboot")) {
		t.Error("unit lacks ExecStart")
	}
}

func TestMenuNixOS(t *testing.T) {
	// NixOS boots from the ISO attached by Bootbeam's layer: it needs NFS, gets the
	// initrd layer and the systemd helper unit.
	for _, nfsUp := range []bool{true, false} {
		a := &App{dir: t.TempDir(), httpPort: "8080", subs: map[chan struct{}]bool{}, nfsActive: nfsUp}
		a.st.Config.AgentKey = "k3y"
		args := "init=/nix/store/rjfzk6pdk9vvwscbrk6phfjmvnmdpgpd-nixos-system-nixos-26.11.3048.458eea23fac6/init nohibernate root=fstab loglevel=4 lsm=landlock,yama,bpf"
		a.st.Images = []*Image{{ID: "nx", Name: "NixOS", Mode: "linux", NixLoop: true, UseNFS: true,
			Kernel: "boot/nix/store/k/bzImage", Initrds: []string{"boot/nix/store/i/initrd"},
			Args: args, NFSArgs: args + " " + nixNFSArgs}}
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "http://192.168.10.1:8080/menu.ipxe?mac=aa:bb:cc:dd:ee:ff", nil)
		r.RemoteAddr = "192.168.10.50:40000"
		a.hMenu(w, r)
		var kernel string
		hook := false
		for _, l := range strings.Split(w.Body.String(), "\n") {
			if strings.HasPrefix(l, "kernel ") && strings.Contains(l, "/f/nx/") {
				kernel = l
			}
			if strings.HasPrefix(l, "initrd ") && strings.Contains(l, "/hook/nx.cpio") {
				hook = true
			}
		}
		if kernel == "" {
			t.Fatal("no kernel line")
		}
		if !strings.Contains(kernel, "systemd.wants="+agentUnitName) {
			t.Errorf("NixOS must get the systemd helper unit: %q", kernel)
		}
		if len(kernel) > 2000 { // the x86 kernel command line is cut at 2048 bytes
			t.Errorf("kernel line is %d bytes", len(kernel))
		}
		if nfsUp {
			for _, want := range []string{"bootbeam.nfsroot=192.168.10.1:/nx", "bootbeam.ip=${net0/ip}", "bootbeam.mac=${net0/mac}", "root=fstab"} {
				if !strings.Contains(kernel, want) {
					t.Errorf("%q missing from %q", want, kernel)
				}
			}
			if !hook {
				t.Error("the initrd layer is not loaded")
			}
		} else if hook || strings.Contains(kernel, "bootbeam.nfsroot") {
			t.Errorf("without NFS nothing of the layer should be used: %q", kernel)
		}
	}
}

func TestNixModulesThroughLinks(t *testing.T) {
	tool, err := exec.LookPath("mksquashfs")
	if err != nil {
		t.Skip("mksquashfs is not installed")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	// the real files live in another store path; the modules folder links to
	// them by an absolute /nix/store path, and lib/modules is a relative link
	real := filepath.Join(src, "aaa-real-kernel-modules", "kernel")
	for _, f := range []string{"net/sunrpc/sunrpc", "fs/nfs_common/grace", "fs/lockd/lockd", "fs/nfs_common/nfs_acl", "fs/netfs/netfs", "fs/nfs/nfs", "fs/nfs/nfsv3"} {
		os.MkdirAll(filepath.Join(real, filepath.Dir(f)), 0o755)
		os.WriteFile(filepath.Join(real, f+".ko.xz"), []byte("module:"+f), 0o644)
	}
	m := filepath.Join(src, "bbb-linux-6.18.68-modules")
	os.MkdirAll(filepath.Join(m, "lib", "real", "6.18.68"), 0o755)
	os.Symlink("real", filepath.Join(m, "lib", "modules"))
	os.Symlink("/nix/store/aaa-real-kernel-modules/kernel", filepath.Join(m, "lib", "real", "6.18.68", "kernel"))
	img := filepath.Join(dir, "x.squashfs")
	if out, err := exec.Command(tool, src, img, "-comp", "zstd", "-noappend", "-quiet", "-no-progress").CombinedOutput(); err != nil {
		t.Skipf("mksquashfs: %v %s", err, out)
	}
	f, _ := os.Open(img)
	defer f.Close()
	st, _ := f.Stat()
	sq, err := openSquashFS(f, st.Size())
	if err != nil {
		t.Fatal(err)
	}
	mods, err := nixModules(sq, "6.18.68")
	if err != nil || len(mods) != 7 {
		t.Fatalf("%v %d", err, len(mods))
	}
}

// Windows Vista and later media always boot their own Windows PE, even when
// an older saved state still names another image's PE.
func TestWimbootUsesOwnPE(t *testing.T) {
	a := &App{dir: t.TempDir(), httpPort: "8080", subs: map[chan struct{}]bool{}}
	a.st.Config.AgentKey = "k3y"
	a.st.Images = []*Image{
		{ID: "vista", Name: "Windows Vista SP2", Mode: "wimboot", Arch: "amd64", PEImage: "win7",
			Wim: []wimFile{{Name: "boot.wim", Path: "sources/boot.wim"}}},
		{ID: "win7", Name: "Windows 7", Mode: "wimboot", Arch: "amd64",
			Wim: []wimFile{{Name: "boot.wim", Path: "sources/boot.wim"}, {Name: "bcd", Path: "boot/bcd"}}},
	}
	var b strings.Builder
	a.writeImageBoot(&b, a.st.Images[0], "http://192.168.10.1:8080")
	boot := b.String()
	if !strings.Contains(boot, "/f/vista/sources/boot.wim") || strings.Contains(boot, "/f/win7/") {
		t.Errorf("a wimboot image must boot its own Windows PE:\n%s", boot)
	}
	if !strings.Contains(boot, "/winpe/vista/install.bat") {
		t.Errorf("install script must stay the image's own:\n%s", boot)
	}
}
