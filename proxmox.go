package main

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

var (
	pveHookMu    sync.Mutex
	pveHookCache = map[string][]byte{}
)

// pveHookArchive builds the extra initrd for Proxmox VE over NFS: the init
// shim, the static helper that mounts the export (its "nfsmount" mode) and
// kernel modules. The installer's own initrd has no network drivers, and its
// nfs.ko comes without the sunrpc.ko it needs, so both are taken from
// pve-installer.squashfs. Cached per ISO, like the NixOS layer.
func pveHookArchive(iso *isoFS) ([]byte, error) {
	if iso.f == nil {
		return nil, errors.New("Proxmox VE needs the ISO file, not a folder")
	}
	key := fmt.Sprintf("%s|%d|%d", iso.f.Name(), iso.size, iso.modTime.UnixNano())
	pveHookMu.Lock()
	defer pveHookMu.Unlock()
	if b, ok := pveHookCache[key]; ok {
		return b, nil
	}
	e, ok := iso.lookup("pve-installer.squashfs")
	if !ok {
		return nil, errors.New("pve-installer.squashfs is missing")
	}
	rd, err := iso.reader(e)
	if err != nil {
		return nil, err
	}
	sq, err := openSquashFS(rd, e.length())
	if err != nil {
		return nil, fmt.Errorf("pve-installer.squashfs: %w", err)
	}
	mods, err := pveModules(sq)
	if err != nil {
		return nil, fmt.Errorf("reading the kernel modules: %w", err)
	}
	b, err := buildPVEArchive(mods, linuxAgent64)
	if err != nil {
		return nil, err
	}
	pveHookCache[key] = b
	return b, nil
}

// pveNICs are the wired network drivers outside kernel/drivers/net/ethernet:
// virtual machines and common USB adapters.
var pveNICs = map[string]bool{
	"vmxnet3": true, "hv_netvsc": true, "virtio_net": true, "xen_netfront": true,
	"r8152": true, "ax88179_178a": true, "asix": true, "cdc_ether": true, "cdc_ncm": true,
}

// pveModules reads the NFS client, the wired network drivers, everything they
// depend on and modprobe's index files, as paths below lib/modules/<version>.
// The installer image holds the modules of one kernel, the one that boots it.
func pveModules(sq *squashFS) ([]cpioFile, error) {
	const top = "usr/lib/modules"
	names, err := sq.list(top)
	if err != nil {
		return nil, err
	}
	var versions []string
	for _, n := range names {
		if strings.HasSuffix(n, "-pve") {
			versions = append(versions, n)
		}
	}
	if len(versions) != 1 {
		return nil, fmt.Errorf("expected the modules of one kernel in pve-installer.squashfs, found %v", versions)
	}
	return netModules(sq, versions[0])
}

// netModules reads those modules for one kernel version.
func netModules(sq *squashFS, version string) ([]cpioFile, error) {
	root := "usr/lib/modules/" + version
	dep, err := sq.readFile(root+"/modules.dep", 8<<20)
	if err != nil {
		return nil, err
	}
	files := pveModuleList(string(dep))
	for _, need := range []string{"sunrpc", "nfs", "nfsv3"} {
		if !slices.ContainsFunc(files, func(p string) bool { return modBase(p) == need }) {
			return nil, fmt.Errorf("the %s module was not found", need)
		}
	}
	need := len(files)
	files = append(files, "modules.dep.bin", "modules.alias.bin", "modules.symbols.bin", "modules.builtin.bin", "modules.builtin.alias.bin", "modules.softdep",
		"modules.dep", "modules.alias", "modules.symbols") // busybox reads the text files
	var out []cpioFile
	for n, rel := range files {
		data, err := sq.readFile(root+"/"+rel, 32<<20)
		if err != nil {
			if n >= need+2 {
				continue // only some systems have the smaller index files
			}
			return nil, fmt.Errorf("%s: %w", rel, err)
		}
		out = append(out, cpioFile{Name: "lib/modules/" + version + "/" + rel, Mode: 0o100644, Data: data})
	}
	return out, nil
}

// pveModuleList picks the modules to carry from the text of modules.dep.
func pveModuleList(dep string) []string {
	want := []string{"nfsv3"}
	for _, ln := range strings.Split(dep, "\n") {
		p, _, ok := strings.Cut(ln, ":")
		if ok && (strings.HasPrefix(p, "kernel/drivers/net/ethernet/") || pveNICs[modBase(p)]) {
			want = append(want, modBase(p))
		}
	}
	return nixDepOrder(dep, want)
}

// buildPVEArchive packs the layer. The modules go below /bootbeam, apart from
// the installer's own /lib/modules, and are loaded with "modprobe -d /bootbeam".
func buildPVEArchive(mods []cpioFile, agent []byte) ([]byte, error) {
	if len(agent) == 0 {
		return nil, errors.New("this build of Bootbeam has no Linux helper built in")
	}
	shim, err := hookFS.ReadFile("hook/bootbeam-pve-init")
	if err != nil {
		return nil, err
	}
	files := []cpioFile{
		{Name: "bootbeam-pve-init", Mode: 0o100755, Data: shim},
		{Name: "bootbeam-agent-amd64", Mode: 0o100755, Data: agent},
	}
	for _, m := range mods {
		m.Name = "bootbeam/" + m.Name
		files = append(files, m)
	}
	return gzipCpio(files)
}

func gzipCpio(files []cpioFile) ([]byte, error) {
	var b bytes.Buffer
	gz, err := gzip.NewWriterLevel(&b, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	if _, err := gz.Write(cpioNewcTree(files)); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
