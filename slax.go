package main

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// Slax (Linux Live Kit). Its initrd has the network drivers and can mount an
// ISO over HTTP itself (from=http://...), reading only the parts it needs. It has no drivers for the
// network cards of virtual machines, so Bootbeam adds those from the ISO.

const slaxDistro = "Slax"

const slaxNote = "Slax reads the ISO from Bootbeam over HTTP while it runs. Nothing is copied into RAM as a whole, and changes are not saved. Bootbeam adds the network drivers for virtual machines (virtio, VMware vmxnet3, Hyper-V), which Slax's boot system lacks."

// ip= is client:server:gateway:netmask; Slax uses the server and gateway
// fields as name servers. BOOTIF= picks the card this computer booted from. Without perchdir= nothing is written to local disks.
const slaxArgs = "rw printk.time=0 consoleblank=0 quiet loglevel=0 vt.global_cursor_default=0" +
	" from={ISO} ip=${net0/ip}:${net0/dns}:${net0/gateway}:${net0/netmask} BOOTIF=01-${net0/mac:hexhyp}"

const (
	slaxKernel = "slax/boot/vmlinuz"
	slaxInitrd = "slax/boot/initrfs.img"
)

var (
	slaxCore = regexp.MustCompile(`^01-core.*\.sb$`)
	// Slax's init loads every module below drivers/net by itself.
	slaxNICs = []string{"virtio_net", "vmxnet3", "hv_netvsc", "xen_netfront"}

	slaxHookMu    sync.Mutex
	slaxHookCache = map[string][]byte{}
)

// slaxHookArchive builds the extra initrd with those drivers. Cached per ISO.
func slaxHookArchive(iso *isoFS) ([]byte, error) {
	if iso.f == nil {
		return nil, errors.New("Slax needs the ISO file, not a folder")
	}
	key := fmt.Sprintf("%s|%d|%d", iso.f.Name(), iso.size, iso.modTime.UnixNano())
	slaxHookMu.Lock()
	defer slaxHookMu.Unlock()
	if b, ok := slaxHookCache[key]; ok {
		return b, nil
	}
	version, err := isoKernelVersion(iso, slaxKernel)
	if err != nil {
		return nil, err
	}
	core := ""
	for _, n := range iso.list("slax/modules") {
		if slaxCore.MatchString(strings.ToLower(n)) {
			core = "slax/modules/" + n
		}
	}
	if core == "" {
		return nil, errors.New("slax/modules/01-core.sb is missing")
	}
	sq, err := isoSquashFS(iso, core)
	if err != nil {
		return nil, err
	}
	have, err := slaxInitrdDeps(iso, version)
	if err != nil {
		return nil, err
	}
	files, err := slaxModules(sq, version, have)
	if err != nil {
		return nil, err
	}
	b, err := gzipCpio(files)
	if err != nil {
		return nil, err
	}
	slaxHookCache[key] = b
	return b, nil
}

// slaxInitrdDeps reads modules.dep from Slax's own initrd.
func slaxInitrdDeps(iso *isoFS, version string) (string, error) {
	e, ok := iso.lookup(slaxInitrd)
	if !ok {
		return "", errors.New(slaxInitrd + " is missing")
	}
	r, err := iso.reader(e)
	if err != nil {
		return "", err
	}
	if e.length() > 256<<20 {
		return "", errors.New(slaxInitrd + " is too large")
	}
	src := make([]byte, e.length())
	if n, err := r.ReadAt(src, 0); err != nil && !(err == io.EOF && n == len(src)) {
		return "", err
	}
	data, err := xzDecode(src)
	if err != nil {
		return "", fmt.Errorf("%s: %w", slaxInitrd, err)
	}
	dep, ok := cpioFind(data, "lib/modules/"+version+"/modules.dep")
	if !ok {
		return "", errors.New("no modules.dep for this kernel in " + slaxInitrd)
	}
	return string(dep), nil
}

// slaxModules returns the missing drivers and a modules.dep that lists them
// after the initrd's own entries (have), which stay as they are. The initrd's
// modprobe is busybox: it reads that text file and nothing else is needed.
func slaxModules(sq *squashFS, version, have string) ([]cpioFile, error) {
	root := "usr/lib/modules/" + version
	dep, err := sq.readFile(root+"/modules.dep", 8<<20)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, ln := range strings.Split(have, "\n") {
		if p, _, ok := strings.Cut(ln, ":"); ok {
			known[modBase(p)] = true
		}
	}
	add := slices.DeleteFunc(nixDepOrder(string(dep), slaxNICs), func(p string) bool { return known[modBase(p)] })
	if len(add) == 0 {
		return nil, nil
	}
	var out []cpioFile
	list := strings.TrimRight(have, "\n") + "\n"
	for _, p := range add {
		data, err := sq.readFile(root+"/"+p, 32<<20)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		out = append(out, cpioFile{Name: "lib/modules/" + version + "/" + p, Mode: 0o100644, Data: data})
	}
	for _, ln := range strings.Split(string(dep), "\n") {
		if p, _, ok := strings.Cut(ln, ":"); ok && slices.Contains(add, p) {
			list += ln + "\n"
		}
	}
	return append(out, cpioFile{Name: "lib/modules/" + version + "/modules.dep", Mode: 0o100644, Data: []byte(list)}), nil
}

// cpioFind returns one file of an unpacked "newc" cpio archive.
func cpioFind(b []byte, name string) ([]byte, bool) {
	for len(b) >= 110 && string(b[:5]) == "07070" {
		size, err1 := strconv.ParseUint(string(b[54:62]), 16, 32)
		nlen, err2 := strconv.ParseUint(string(b[94:102]), 16, 32)
		if err1 != nil || err2 != nil || nlen == 0 {
			return nil, false
		}
		start := (110 + int(nlen) + 3) &^ 3
		end := start + int(size)
		if start > len(b) || end > len(b) {
			return nil, false
		}
		n := strings.TrimPrefix(string(b[110:110+int(nlen)-1]), "./")
		if n == name {
			return b[start:end], true
		}
		if n == "TRAILER!!!" {
			return nil, false
		}
		b = b[min((end+3)&^3, len(b)):]
	}
	return nil, false
}
