package main

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// NixOS live ISOs boot through a systemd initrd that waits for a disk with the
// ISO's volume label, mounts it at /iso and loop-mounts nix-store.squashfs from
// there. That initrd has no network code at all: no DHCP client, no NFS or CIFS
// modules, no mount.nfs. Bootbeam therefore adds one small initrd layer that
// does the missing part before the wait begins:
//
//   - iPXE passes the address it already has on the kernel line;
//   - the NFS client modules, taken from the very kernel build that is booting
//     (they are inside nix-store.squashfs), are loaded with insmod;
//   - Bootbeam's NFS export is mounted and the ISO file inside it is attached as
//     a loop device, so udev creates the by-label link and the normal boot goes
//     on exactly as from a CD.
//
// Nothing is copied into RAM.

// nixImageName is the hidden file in Bootbeam's NFS export (and HTTP tree) that
// stands for the whole ISO.
const nixImageName = ".bootbeam-image.iso"

// rawImageEntry is a file entry that covers the ISO file from its first byte.
func (i *isoFS) rawImageEntry() isoEntry {
	return isoEntry{name: nixImageName, ext: 0, size: i.size}
}

const nixNFSArgs = "bootbeam.nfsroot={NFSHOST}:{NFSEXPORT} bootbeam.ip=${net0/ip} bootbeam.mask=${net0/netmask} bootbeam.gw=${net0/gateway} bootbeam.mac=${net0/mac}"

const nixOSNote = "NixOS needs Bootbeam's NFS share. Its initrd has no network code, so Bootbeam adds a small layer that brings up the network card, loads the NFS modules from the ISO and attaches the ISO file as a disk. Nothing is copied into RAM. Only virtio-net and vmxnet3 cards work, because those are the only network drivers in NixOS's initrd. Experimental."

type nixInfo struct {
	kernel  string
	initrd  string
	args    string
	version string // kernel version, such as 6.18.68
}

var nixKernelRE = regexp.MustCompile(`-linux-([0-9][^/]*)/[^/]+$`)

// findNixOS reads the first boot entry of the ISO's grub.cfg.
func findNixOS(i *isoFS) (nixInfo, bool) {
	var cfg string
	for _, p := range []string{"EFI/BOOT/grub.cfg", "boot/grub/grub.cfg"} {
		if cfg = i.readFile(p, 1<<20); cfg != "" {
			break
		}
	}
	return parseNixGrub(cfg, i)
}

func parseNixGrub(cfg string, i *isoFS) (nixInfo, bool) {
	var nx nixInfo
	lines := strings.Split(strings.ReplaceAll(cfg, "\r", ""), "\n")
	for n := 0; n < len(lines); n++ {
		f := strings.Fields(lines[n])
		if len(f) < 2 || (f[0] != "linux" && f[0] != "linuxefi") {
			continue
		}
		nx.kernel = strings.TrimPrefix(path.Clean("/"+f[1]), "/")
		var keep []string
		for _, w := range f[2:] {
			if strings.HasPrefix(w, "$") || w == "splash" { // ${isoboot} is only for booting from a loopback file
				continue
			}
			keep = append(keep, w)
		}
		nx.args = strings.Join(keep, " ")
		for m := n + 1; m < len(lines) && m < n+6; m++ {
			g := strings.Fields(lines[m])
			if len(g) >= 2 && (g[0] == "initrd" || g[0] == "initrdefi") {
				nx.initrd = strings.TrimPrefix(path.Clean("/"+g[1]), "/")
				break
			}
		}
		break
	}
	if nx.kernel == "" || nx.initrd == "" {
		return nixInfo{}, false
	}
	if m := nixKernelRE.FindStringSubmatch(nx.kernel); m != nil {
		nx.version = m[1]
	}
	if i != nil {
		if _, ok := i.lookup(nx.kernel); !ok {
			return nixInfo{}, false
		}
		if _, ok := i.lookup(nx.initrd); !ok {
			return nixInfo{}, false
		}
	}
	return nx, true
}

// ---------- kernel modules ----------

type nixModule struct {
	name string // such as sunrpc
	file string // base name inside the archive, with its extension
	data []byte
}

// The NFS client and what it needs, in loading order. Used when the modules
// directory has no modules.dep; a name that does not exist is skipped (several
// of them are built into some kernels).
var nixNFSModules = []string{"sunrpc", "grace", "lockd", "nfs_acl", "netfs", "nfs_localio", "nfs", "nfsv3"}

var nixModuleDirs = []string{"kernel/net/sunrpc", "kernel/fs/nfs", "kernel/fs/nfs_common", "kernel/fs/lockd", "kernel/fs/netfs", "kernel/fs/nfsd"}

func modBase(file string) string {
	b := path.Base(file)
	if i := strings.Index(b, ".ko"); i > 0 {
		b = b[:i]
	}
	return strings.ReplaceAll(b, "-", "_")
}

// nixModules reads the NFS client modules for one kernel version out of
// nix-store.squashfs, in the order they must be loaded.
func nixModules(sq *squashFS, version string) ([]nixModule, error) {
	sq.follow = true // the modules folder is made of links in some builds
	top, err := sq.list("")
	if err != nil {
		return nil, err
	}
	suffix := "-linux-" + version + "-modules"
	var dir string
	for _, n := range top {
		if strings.HasSuffix(n, suffix) {
			dir = n
			break
		}
	}
	if dir == "" {
		return nil, fmt.Errorf("no kernel modules for %s in nix-store.squashfs", version)
	}
	root := dir + "/lib/modules/" + version

	var files []string // paths below root, in loading order
	if dep, err := sq.readFile(root+"/modules.dep", 8<<20); err == nil {
		files = nixDepOrder(string(dep), []string{"nfsv3"})
	}
	if len(files) == 0 {
		files = nixFallbackOrder(sq, root)
	}
	if len(files) == 0 {
		return nil, errors.New("the NFS modules were not found in nix-store.squashfs")
	}
	var out []nixModule
	for _, rel := range files {
		data, err := sq.readFile(root+"/"+rel, 16<<20)
		if err != nil {
			return nil, err
		}
		out = append(out, nixModule{name: modBase(rel), file: path.Base(rel), data: data})
	}
	return out, nil
}

// nixDepOrder walks modules.dep ("path: dep1 dep2 ...", the first dependency
// is the one nearest to the module) and returns the paths of the wanted modules
// and everything they need, dependencies first.
func nixDepOrder(dep string, want []string) []string {
	deps := map[string][]string{}
	byName := map[string]string{}
	for _, ln := range strings.Split(dep, "\n") {
		k, v, ok := strings.Cut(ln, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		deps[k] = strings.Fields(v)
		byName[modBase(k)] = k
	}
	var order []string
	seen := map[string]bool{}
	var visit func(p string)
	visit = func(p string) {
		if seen[p] {
			return
		}
		seen[p] = true
		d := deps[p]
		for j := len(d) - 1; j >= 0; j-- {
			visit(d[j])
		}
		order = append(order, p)
	}
	for _, w := range want {
		if p, ok := byName[w]; ok {
			visit(p)
		}
	}
	return order
}

func nixFallbackOrder(sq *squashFS, root string) []string {
	var out []string
	for _, name := range nixNFSModules {
		found := ""
		for _, d := range nixModuleDirs {
			names, err := sq.list(root + "/" + d)
			if err != nil {
				continue
			}
			sort.Strings(names)
			for _, n := range names {
				if modBase(n) == name && strings.Contains(n, ".ko") {
					found = d + "/" + n
					break
				}
			}
			if found != "" {
				break
			}
		}
		if found != "" {
			out = append(out, found)
		}
	}
	return out
}

// ---------- the initrd layer ----------

const nixServiceUnit = `[Unit]
Description=Bootbeam: attach the network ISO as a disk
DefaultDependencies=no
After=systemd-udevd.service
Wants=systemd-udevd.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bootbeam/agent nixboot
TimeoutStartSec=170
StandardOutput=journal+console
StandardError=journal+console
`

const nixDropIn = `[Unit]
Wants=bootbeam-live.service
`

var (
	nixCacheMu sync.Mutex
	nixCache   = map[string][]byte{}
)

// nixHookArchive builds the extra initrd for a NixOS ISO. It is cached per ISO
// (path, size and modification time), because it takes a few reads inside the
// 4 GB squashfs.
func nixHookArchive(iso *isoFS) ([]byte, error) {
	if iso.f == nil {
		return nil, errors.New("NixOS needs the ISO file, not a folder")
	}
	key := fmt.Sprintf("%s|%d|%d", iso.f.Name(), iso.size, iso.modTime.UnixNano())
	nixCacheMu.Lock()
	defer nixCacheMu.Unlock()
	if b, ok := nixCache[key]; ok {
		return b, nil
	}
	nx, ok := findNixOS(iso)
	if !ok {
		return nil, errors.New("cannot read the boot entry from grub.cfg")
	}
	e, ok := iso.lookup("nix-store.squashfs")
	if !ok {
		return nil, errors.New("nix-store.squashfs is missing")
	}
	rd, err := iso.reader(e)
	if err != nil {
		return nil, err
	}
	sq, err := openSquashFS(rd, e.length())
	if err != nil {
		return nil, fmt.Errorf("nix-store.squashfs: %w", err)
	}
	mods, err := nixModules(sq, nx.version)
	if err != nil {
		return nil, fmt.Errorf("reading the NFS modules: %w", err)
	}
	if len(linuxAgent64) == 0 {
		return nil, errors.New("this build of Bootbeam has no Linux helper built in")
	}
	b := buildNixArchive(mods, linuxAgent64)
	nixCache[key] = b
	return b, nil
}

func buildNixArchive(mods []nixModule, agent []byte) []byte {
	files := []cpioFile{
		{Name: "bootbeam/agent", Mode: 0o100755, Data: agent},
		{Name: "etc/systemd/system.control/bootbeam-live.service", Mode: 0o100644, Data: []byte(nixServiceUnit)},
		{Name: "etc/systemd/system.control/sysinit.target.d/10-bootbeam.conf", Mode: 0o100644, Data: []byte(nixDropIn)},
	}
	for n, m := range mods {
		files = append(files, cpioFile{Name: fmt.Sprintf("bootbeam/mods/%02d-%s", n, m.file), Mode: 0o100644, Data: m.data})
	}
	return cpioNewcTree(files)
}
