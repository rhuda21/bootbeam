package main

import (
	"errors"
	"fmt"
	"io"
	"sync"
)

// Some live systems look for their files on local disks only and have no
// network code (MX Linux, antiX, Puppy). They get an extra initrd with the
// network drivers and NFS client of the kernel that is booting, taken from the
// ISO itself, and the helper that attaches the ISO on Bootbeam's NFS export as
// a disk. Nothing is copied into RAM.

var (
	loopLayerMu    sync.Mutex
	loopLayerCache = map[string][]byte{}
)

// loopLayer builds that initrd once per ISO. kernel and modules are the paths
// of the kernel and of the SquashFS file that holds its modules.
func loopLayer(iso *isoFS, distro, kernel, modules string, build func(mods []cpioFile, agent []byte) ([]byte, error)) ([]byte, error) {
	if iso.f == nil {
		return nil, errors.New(distro + " needs the ISO file, not a folder")
	}
	if len(linuxAgent64) == 0 {
		return nil, errors.New("this build of Bootbeam has no Linux helper built in")
	}
	key := fmt.Sprintf("%s|%d|%d", iso.f.Name(), iso.size, iso.modTime.UnixNano())
	loopLayerMu.Lock()
	defer loopLayerMu.Unlock()
	if b, ok := loopLayerCache[key]; ok {
		return b, nil
	}
	version, err := isoKernelVersion(iso, kernel)
	if err != nil {
		return nil, err
	}
	sq, err := isoSquashFS(iso, modules)
	if err != nil {
		return nil, err
	}
	mods, err := netModules(sq, version)
	if err != nil {
		return nil, fmt.Errorf("reading the kernel modules: %w", err)
	}
	b, err := build(mods, linuxAgent64)
	if err != nil {
		return nil, err
	}
	loopLayerCache[key] = b
	return b, nil
}

// isoKernelVersion reads the version out of a kernel file on the ISO.
func isoKernelVersion(iso *isoFS, kernel string) (string, error) {
	e, ok := iso.lookup(kernel)
	if !ok {
		return "", errors.New(kernel + " is missing")
	}
	r, err := iso.reader(e)
	if err != nil {
		return "", err
	}
	head := make([]byte, 64<<10)
	n, err := r.ReadAt(head, 0)
	if err != nil && err != io.EOF {
		return "", err
	}
	version := debKernelVersion(head[:n])
	if version == "" {
		return "", errors.New("cannot read the kernel version")
	}
	return version, nil
}

// isoSquashFS opens a SquashFS file on the ISO.
func isoSquashFS(iso *isoFS, name string) (*squashFS, error) {
	e, ok := iso.lookup(name)
	if !ok {
		return nil, errors.New(name + " is missing")
	}
	r, err := iso.reader(e)
	if err != nil {
		return nil, err
	}
	sq, err := openSquashFS(r, e.length())
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return sq, nil
}
