package main

import (
	"archive/tar"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// Debian installer DVD over the network.
//
// The DVD's own installer initrd is the "cdrom" flavour: it expects to find a
// disc, and takes the network card drivers, the file system drivers and the
// rest of the installer from the .udeb packages on that disc. Other Linux
// images prefer NFS when available, but this installer kernel has no NFS
// client, so Bootbeam hands it the ISO as a network block device:
//
//   - an extra initrd layer carries the helper, the nbd module and every
//     network card module (taken from the very kernel udebs on the DVD) and a
//     startup script that runs before the installer's main menu;
//   - the helper loads the card's driver, gives it the address iPXE already got,
//     starts a local NBD service and attaches the ISO as /dev/nbd0, answering
//     kernel reads with HTTP Range requests to Bootbeam;
//   - the kernel line presets the installer's CD-ROM questions to /dev/nbd0.

type debInfo struct {
	dir, kernel, initrd, arch, abi string
}

var debArchDirs = []struct{ dir, arch string }{
	{"install.amd", "amd64"}, {"install.386", "i386"}, {"install.a64", "arm64"}, {"install", "amd64"},
}

const debLoopArgs = "bootbeam.iso={ISO} bootbeam.ip=${net0/ip} bootbeam.mask=${net0/netmask} bootbeam.gw=${net0/gateway} bootbeam.mac=${net0/mac} " +
	"cdrom-detect/load_media=false cdrom-detect/retry=false cdrom-detect/manual_config=true cdrom-detect/cdrom_module=none cdrom-detect/cdrom_device=/dev/nbd0 netcfg/enable=false"

const debDVDNote = "Debian installer disc (Debian, Kali and similar). Bootbeam adds a layer to the installer's initrd that loads the network card driver from the DVD, serves the ISO to the kernel as a network block device (/dev/nbd0). If the installer asks for the CD-ROM module and device, choose none and /dev/nbd0. Nothing is copied into RAM. Only amd64 is supported. Other Linux images keep using NFS when it is available."

var debUdebRE = regexp.MustCompile(`^(.+?)-modules-(.+)-di_[^/]*\.udeb$`)
var debKernelUdebRE = regexp.MustCompile(`^kernel-image-(.+)-di_[^/]*\.udeb$`)

// findDebianDVD recognises a Debian installer disc.
func findDebianDVD(i *isoFS) (debInfo, bool) {
	// Debian and its installer-compatible relatives (Kali, ...) share this layout:
	// the installer in install*/ and the packages in pool/ and dists/.
	info := i.readFile(".disk/info", 256)
	if _, ok := i.lookup("pool"); !ok {
		return debInfo{}, false
	}
	if _, ok := i.lookup("dists"); !ok {
		return debInfo{}, false
	}
	for _, d := range debArchDirs {
		if _, ok := i.lookup(d.dir + "/vmlinuz"); !ok {
			continue
		}
		ir := d.dir + "/initrd.gz"
		if _, ok := i.lookup(ir); !ok {
			continue
		}
		arch := d.arch
		for _, w := range []string{"arm64", "i386", "amd64"} { // the disc's own label wins over the folder name
			if strings.Contains(info, w) {
				arch = w
				break
			}
		}
		return debInfo{dir: d.dir, kernel: d.dir + "/vmlinuz", initrd: ir, arch: arch}, true
	}
	return debInfo{}, false
}

// debKernelVersion reads the version string of an x86 bzImage ("6.1.0-18-amd64").
func debKernelVersion(b []byte) string {
	if len(b) < 0x210 || string(b[0x202:0x206]) != "HdrS" {
		return ""
	}
	off := 0x200 + int(binary.LittleEndian.Uint16(b[0x20e:]))
	if off <= 0 || off >= len(b) {
		return ""
	}
	end := bytes.IndexByte(b[off:], 0)
	if end < 0 {
		return ""
	}
	f := strings.Fields(string(b[off : off+end]))
	if len(f) == 0 {
		return ""
	}
	return f[0]
}

type debUdeb struct {
	file, group string
}

// debUdebDirs finds the folders of the disc's pool that hold kernel udebs:
// pool/main/l/linux* normally, otherwise any folder below pool that has one.
func debUdebDirs(i *isoFS) []string {
	var dirs []string
	for _, n := range i.list("pool/main/l") {
		if strings.HasPrefix(n, "linux") {
			dirs = append(dirs, "pool/main/l/"+n)
		}
	}
	has := func(d string) bool {
		for _, n := range i.list(d) {
			if debKernelUdebRE.MatchString(n) || debUdebRE.MatchString(n) {
				return true
			}
		}
		return false
	}
	for _, d := range dirs {
		if has(d) {
			return dirs
		}
	}
	dirs = nil
	var walk func(d string, depth int)
	walk = func(d string, depth int) {
		if depth > 4 {
			return
		}
		for _, n := range i.list(d) {
			e, ok := i.lookup(d + "/" + n)
			if !ok || !e.dir {
				continue
			}
			sub := d + "/" + n
			if has(sub) {
				dirs = append(dirs, sub)
			}
			walk(sub, depth+1)
		}
	}
	walk("pool", 0)
	return dirs
}

// debUdebs lists the kernel udebs on the disc and the kernel ABI to use.
func debUdebs(i *isoFS, hint string) ([]debUdeb, string, error) {
	dirs := debUdebDirs(i)
	type cand struct{ file, group, abi string }
	var all []cand
	abis := map[string]bool{}
	for _, d := range dirs {
		for _, n := range i.list(d) {
			if m := debKernelUdebRE.FindStringSubmatch(n); m != nil {
				all = append(all, cand{d + "/" + n, "kernel-image", m[1]})
				abis[m[1]] = true
			} else if m := debUdebRE.FindStringSubmatch(n); m != nil {
				all = append(all, cand{d + "/" + n, m[1], m[2]})
				abis[m[2]] = true
			}
		}
	}
	if len(abis) == 0 {
		return nil, "", fmt.Errorf("no kernel packages (.udeb) found in the disc's pool (looked in %d folders)", len(dirs))
	}
	abi := hint
	if !abis[abi] {
		var list []string
		for a := range abis {
			if !strings.Contains(a, "-rt-") && !strings.Contains(a, "cloud") {
				list = append(list, a)
			}
		}
		if len(list) == 0 {
			for a := range abis {
				list = append(list, a)
			}
		}
		sort.Strings(list)
		abi = list[len(list)-1]
	}
	// Every kernel package of this kernel is read: the NFS, loop and isofs
	// modules sit in different packages across Debian releases, and the
	// dependency walk below only keeps what is needed.
	var out []debUdeb
	for _, c := range all {
		if c.abi == abi {
			out = append(out, debUdeb{c.file, c.group})
		}
	}
	return out, abi, nil
}

// debNICGroups are the udebs whose modules are candidates for the network card.
var debNICGroups = map[string]bool{"nic": true, "nic-shared": true, "nic-usb": true, "virtio": true}

type debMod struct {
	name    string
	data    []byte
	deps    []string
	aliases []string
	nic     bool
}

func decompressAny(name string, b []byte) ([]byte, error) {
	switch {
	case strings.HasSuffix(name, ".xz"):
		return xzDecode(b)
	case strings.HasSuffix(name, ".gz"):
		r, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		return io.ReadAll(r)
	case strings.HasSuffix(name, ".zst"):
		d, err := zstd.NewReader(nil)
		if err != nil {
			return nil, err
		}
		defer d.Close()
		return d.DecodeAll(b, nil)
	case strings.HasSuffix(name, ".bz2"):
		return io.ReadAll(bzip2.NewReader(bytes.NewReader(b)))
	}
	return b, nil
}

// udebData returns the data.tar member of a .udeb (an ar archive).
func udebData(b []byte) ([]byte, error) {
	if len(b) < 8 || string(b[:8]) != "!<arch>\n" {
		return nil, errors.New("not an ar archive")
	}
	p := 8
	for p+60 <= len(b) {
		name := strings.TrimSpace(string(b[p : p+16]))
		var size int
		fmt.Sscanf(strings.TrimSpace(string(b[p+48:p+58])), "%d", &size)
		p += 60
		if p+size > len(b) {
			break
		}
		if strings.HasPrefix(name, "data.tar") {
			return decompressAny(strings.TrimSuffix(name, "/"), b[p:p+size])
		}
		p += size + size%2
	}
	return nil, errors.New("no data.tar in the package")
}

func modInfo(ko []byte) (deps, aliases []string) {
	f, err := elf.NewFile(bytes.NewReader(ko))
	if err != nil {
		return
	}
	s := f.Section(".modinfo")
	if s == nil {
		return
	}
	d, err := s.Data()
	if err != nil {
		return
	}
	for _, kv := range bytes.Split(d, []byte{0}) {
		k, v, ok := strings.Cut(string(kv), "=")
		if !ok {
			continue
		}
		switch k {
		case "depends":
			for _, x := range strings.Split(v, ",") {
				if x = strings.TrimSpace(x); x != "" {
					deps = append(deps, strings.ReplaceAll(x, "-", "_"))
				}
			}
		case "alias":
			aliases = append(aliases, v)
		}
	}
	return
}

func readUdebModules(tarData []byte, nic bool, into map[string]*debMod) error {
	tr := tar.NewReader(bytes.NewReader(tarData))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg || !strings.Contains(h.Name, ".ko") || !strings.Contains(h.Name, "/lib/modules/") {
			continue
		}
		raw, err := io.ReadAll(tr)
		if err != nil {
			return err
		}
		ko, err := decompressAny(h.Name, raw)
		if err != nil {
			continue
		}
		deps, aliases := modInfo(ko)
		n := modBase(h.Name)
		into[n] = &debMod{name: n, data: ko, deps: deps, aliases: aliases, nic: nic}
	}
}

// debModuleSet picks what the layer carries: the nbd module, every network
// card module and all of their dependencies, in loading order for the base
// ones.
func debModuleSet(mods map[string]*debMod) (base []string, keep map[string]*debMod) {
	keep = map[string]*debMod{}
	var order []string
	var visit func(n string, seen map[string]bool)
	visit = func(n string, seen map[string]bool) {
		m := mods[n]
		if m == nil || seen[n] {
			return
		}
		seen[n] = true
		for _, d := range m.deps {
			visit(d, seen)
		}
		keep[n] = m
		order = append(order, n)
	}
	seen := map[string]bool{}
	for _, w := range []string{"nbd"} {
		visit(w, seen)
	}
	base = order
	var nics []string
	for n, m := range mods {
		if m.nic {
			nics = append(nics, n)
		}
	}
	sort.Strings(nics)
	for _, n := range nics {
		visit(n, seen)
	}
	return base, keep
}

const debStartup = "#!/bin/sh\n[ -x /bootbeam/agent ] && /bootbeam/agent debboot\n"

func buildDebArchive(mods map[string]*debMod, agent []byte) []byte {
	base, keep := debModuleSet(mods)
	var names []string
	for n := range keep {
		names = append(names, n)
	}
	sort.Strings(names)
	var idx strings.Builder
	// No directory entries for lib/: in newer installers /lib is a link to
	// usr/lib, and the kernel replaces a link by a real directory when an
	// archive has a directory entry of that name, which breaks the installer.
	// debian-installer-startup.d exists in every installer initrd.
	files := []cpioFile{
		{Name: "lib/debian-installer-startup.d/S39bootbeam", Mode: 0o100755, Data: []byte(debStartup)},
		{Name: "bootbeam", Mode: 0o040755},
		{Name: "bootbeam/mods", Mode: 0o040755},
		{Name: "bootbeam/agent", Mode: 0o100755, Data: agent},
	}
	for _, n := range names {
		m := keep[n]
		al := m.aliases
		if !m.nic {
			al = nil
		}
		fmt.Fprintf(&idx, "%s\t%s\t%s\n", n, strings.Join(m.deps, ","), strings.Join(al, " "))
		files = append(files, cpioFile{Name: "bootbeam/mods/" + n + ".ko", Mode: 0o100644, Data: m.data})
	}
	files = append(files,
		cpioFile{Name: "bootbeam/mods/index", Mode: 0o100644, Data: []byte(idx.String())},
		cpioFile{Name: "bootbeam/mods/base", Mode: 0o100644, Data: []byte(strings.Join(base, "\n") + "\n")})
	raw := cpioNewc(files)
	var z bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&z, gzip.BestSpeed)
	zw.Write(raw)
	zw.Close()
	return z.Bytes()
}

var (
	debCacheMu sync.Mutex
	debCache   = map[string][]byte{}
)

// debHookArchive builds (and caches) the extra initrd for a Debian DVD.
func debHookArchive(iso *isoFS) ([]byte, error) {
	if iso.f == nil {
		return nil, errors.New("the Debian installer needs the ISO file, not a folder")
	}
	key := fmt.Sprintf("%s|%d|%d", iso.f.Name(), iso.size, iso.modTime.UnixNano())
	debCacheMu.Lock()
	defer debCacheMu.Unlock()
	if b, ok := debCache[key]; ok {
		return b, nil
	}
	out, err := debBuild(iso, linuxAgent64)
	if err != nil {
		return nil, err
	}
	debCache[key] = out
	return out, nil
}

func debBuild(iso *isoFS, agent []byte) ([]byte, error) {
	if len(agent) == 0 {
		return nil, errors.New("this build of Bootbeam has no Linux helper built in")
	}
	di, ok := findDebianDVD(iso)
	if !ok {
		return nil, errors.New("this is not a Debian installer disc")
	}
	hint := ""
	if e, ok := iso.lookup(di.kernel); ok {
		if r, err := iso.reader(e); err == nil {
			buf := make([]byte, 64<<10)
			n, _ := r.ReadAt(buf, 0)
			hint = debKernelVersion(buf[:n])
		}
	}
	udebs, abi, err := debUdebs(iso, hint)
	if err != nil {
		return nil, err
	}
	mods := map[string]*debMod{}
	for _, u := range udebs {
		e, ok := iso.lookup(u.file)
		if !ok {
			continue
		}
		r, err := iso.reader(e)
		if err != nil {
			return nil, err
		}
		b := make([]byte, e.length())
		if _, err := r.ReadAt(b, 0); err != nil && err != io.EOF {
			return nil, err
		}
		tarData, err := udebData(b)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path.Base(u.file), err)
		}
		if err := readUdebModules(tarData, debNICGroups[u.group], mods); err != nil {
			return nil, fmt.Errorf("%s: %w", path.Base(u.file), err)
		}
	}
	nics := 0
	for _, m := range mods {
		if m.nic {
			nics++
		}
	}
	if nics == 0 || len(mods) == 0 {
		return nil, fmt.Errorf("no network card modules found in the disc's kernel packages (kernel %s, %d packages read)", abi, len(udebs))
	}
	if mods["nbd"] == nil {
		return nil, fmt.Errorf("the nbd module is not in the disc's kernel packages (kernel %s, %d packages read)", abi, len(udebs))
	}
	return buildDebArchive(mods, agent), nil
}
