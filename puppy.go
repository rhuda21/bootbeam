package main

import (
	"errors"
	"regexp"
	"strings"
)

// Puppy Linux and its many variants (Woof-CE builds): the kernel, initrd.gz and
// a set of SquashFS files (puppy_*.sfs, zdrv_*.sfs with the kernel modules ...)
// lie in the top folder of the ISO. See looplayer.go for how it boots.

const puppyDistro = "Puppy Linux"

const puppyNote = "Puppy Linux needs Bootbeam's NFS share. Its boot system has no network code, so Bootbeam adds a small layer with the network drivers from the ISO and attaches the ISO as a disk. With enough memory, Puppy then copies its own files into RAM."

// The ISO's own arguments, without "pfix=fsck,fsckp": a network boot should not
// repair file systems on the computer's disks.
const puppyArgs = "pmedia=cd"

var (
	puppySFS     = regexp.MustCompile(`^puppy_.+\.sfs$`)
	puppyDrivers = regexp.MustCompile(`^zdrv_.+\.sfs$`)
	specLine     = regexp.MustCompile(`(?m)^(DISTRO_NAME|DISTRO_VERSION)=["']?([^"'\r\n]*)`)
)

func puppyFile(i *isoFS, re *regexp.Regexp) string {
	for _, n := range i.list("") {
		if re.MatchString(strings.ToLower(n)) {
			return n
		}
	}
	return ""
}

func puppyName(i *isoFS) string {
	var name, version string
	for _, m := range specLine.FindAllStringSubmatch(i.readFile("DISTRO_SPECS", 64<<10), -1) {
		if m[1] == "DISTRO_NAME" {
			name = m[2]
		} else {
			version = m[2]
		}
	}
	if name == "" {
		return ""
	}
	return strings.TrimSpace(name + " " + version)
}

func puppyHookArchive(iso *isoFS) ([]byte, error) {
	return loopLayer(iso, puppyDistro, "vmlinuz", puppyFile(iso, puppyDrivers), buildPuppyArchive)
}

func buildPuppyArchive(mods []cpioFile, agent []byte) ([]byte, error) {
	if len(agent) == 0 {
		return nil, errors.New("this build of Bootbeam has no Linux helper built in")
	}
	script, err := hookFS.ReadFile("hook/puppy-boot-specs")
	if err != nil {
		return nil, err
	}
	files := []cpioFile{
		{Name: "BOOT_SPECS", Mode: 0o100644, Data: script},
		{Name: "bootbeam/agent", Mode: 0o100755, Data: agent},
	}
	// Puppy's initrd has no modules of its own, and its modprobe (busybox)
	// only looks in /lib/modules.
	return gzipCpio(append(files, mods...))
}
