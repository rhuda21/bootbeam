package main

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

// "Compatibility hook" (the idea behind Ventoy's initrd hooks): for ISOs whose
// own initrd cannot fetch an image over the network, we append a tiny extra
// initrd (a cpio archive made on the fly) with two scripts. They download the
// ISO into RAM and expose it as /dev/loop7, where casper / live-boot expect to
// find their medium. Kernel and original initrd stay untouched.

//go:embed hook/bootbeam-init hook/bootbeam-debian-init hook/bootbeam-fetch hook/bootbeam-pve-init hook/mx-3.sh hook/puppy-boot-specs hook/70bootbeam
var hookFS embed.FS

//go:embed hook/archbang-config hook/archbang-nfs hook/archbang-udhcpc
var archBangHookFS embed.FS

//go:embed hook/opensuse-genrules hook/opensuse-live-root
var suseHookFS embed.FS

type cpioFile struct {
	Name string
	Mode uint32
	Data []byte
}

// cpioNewc writes a "newc" cpio archive, the format the Linux kernel unpacks as
// an initramfs (several of them may be concatenated).
func cpioNewc(files []cpioFile) []byte {
	var b bytes.Buffer
	pad := func() {
		for b.Len()%4 != 0 {
			b.WriteByte(0)
		}
	}
	ino := uint32(0x7e57)
	write := func(name string, mode uint32, data []byte) {
		ino++
		nlink := uint32(1)
		fmt.Fprintf(&b, "070701%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X",
			ino, mode, 0, 0, nlink, uint32(time.Now().Unix()), len(data), 0, 0, 0, 0, len(name)+1, 0)
		b.WriteString(name)
		b.WriteByte(0)
		pad()
		b.Write(data)
		pad()
	}
	for _, f := range files {
		write(f.Name, f.Mode, f.Data)
	}
	write("TRAILER!!!", 0, nil)
	return b.Bytes()
}

// cpioNewcTree is cpioNewc with an entry for every parent directory first. The
// kernel does not create missing parent directories while it unpacks an
// initramfs; a directory that already exists is kept as it is.
func cpioNewcTree(files []cpioFile) []byte {
	var all []cpioFile
	made := map[string]bool{}
	for _, f := range files {
		parts := strings.Split(f.Name, "/")
		for n := 1; n < len(parts); n++ {
			d := strings.Join(parts[:n], "/")
			if !made[d] {
				made[d] = true
				all = append(all, cpioFile{Name: d, Mode: 0o040755})
			}
		}
		all = append(all, f)
	}
	return cpioNewc(all)
}

func hookArchive() []byte {
	var files []cpioFile
	for _, n := range []string{"bootbeam-init", "bootbeam-debian-init", "bootbeam-fetch"} {
		data, _ := hookFS.ReadFile("hook/" + n)
		files = append(files, cpioFile{Name: n, Mode: 0o100755, Data: data})
	}
	// The installer for the Linux live helper. /bootbeam-init (below) copies it
	// into the distro's own initramfs tree at boot, after the kernel has
	// unpacked everything, so no distro-specific path has to be guessed here.
	if data, err := hookFS.ReadFile("hook/70bootbeam"); err == nil {
		files = append(files, cpioFile{Name: "bootbeam-live-agent", Mode: 0o100755, Data: data})
	}
	// The helper itself (64-bit x86), so that installing it never depends on
	// wget or curl being inside the distro's initrd - Debian live-boot
	// initrds often have neither. Other architectures download it instead.
	if len(linuxAgent64) > 0 {
		files = append(files, cpioFile{Name: "bootbeam-agent-amd64", Mode: 0o100755, Data: linuxAgent64})
	}
	return cpioNewc(files)
}

// archBangHookArchive is the extra initrd for ArchBang media. It replaces
// /config to add the archiso_nfs hook after archiso and carries the hook, its
// DHCP event script and the static helper that mounts NFS (the mode of the
// same Linux helper used by the live desktop agent).
func archBangHookArchive() []byte {
	read := func(name string) []byte {
		data, _ := archBangHookFS.ReadFile("hook/" + name)
		return data
	}
	files := []cpioFile{
		{Name: "config", Mode: 0o100644, Data: read("archbang-config")},
		{Name: "hooks/archiso_nfs", Mode: 0o100755, Data: read("archbang-nfs")},
		{Name: "bootbeam-archbang-udhcpc", Mode: 0o100755, Data: read("archbang-udhcpc")},
	}
	if len(linuxAgent64) > 0 {
		files = append(files, cpioFile{Name: "bootbeam-agent-amd64", Mode: 0o100755, Data: linuxAgent64})
	}
	return cpioNewc(files)
}

// suseHookArchive is the extra initrd for openSUSE Live over NFS. It adds a
// dracut hook that swaps kiwi-live's udev rule for Bootbeam's script, and that
// script. Both are plain text, and the NFS client is already in openSUSE's
// own initrd (modules and mount.nfs), so nothing else is carried.
func suseHookArchive() []byte {
	read := func(name string) []byte {
		data, _ := suseHookFS.ReadFile("hook/" + name)
		return data
	}
	return cpioNewc([]cpioFile{
		{Name: "var/lib/dracut/hooks/pre-udev/31-bootbeam-live-genrules.sh", Mode: 0o100755, Data: read("opensuse-genrules")},
		{Name: "usr/sbin/bootbeam-live-root", Mode: 0o100755, Data: read("opensuse-live-root")},
	})
}

// /hook/<id>.cpio : the extra initrd for one image.
func (a *App) hHook(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/hook/"), ".cpio")
	im, iso := a.findImage(id)
	if im == nil {
		http.NotFound(w, r)
		return
	}
	if im.PVE && im.UseNFS {
		if iso == nil {
			http.Error(w, "cannot open the ISO", http.StatusInternalServerError)
			return
		}
		data, err := pveHookArchive(iso)
		if err != nil {
			log.Printf("Proxmox initrd layer for %s: %v", im.Name, err)
			http.Error(w, "Proxmox initrd layer: "+err.Error(), http.StatusInternalServerError)
			return
		}
		a.noteHTTP(r, im, "Loading the Proxmox NFS initrd layer")
		http.ServeContent(w, r, "bootbeam-pve-hook.cpio", time.Time{}, bytes.NewReader(data))
		return
	}
	if im.Distro == slaxDistro {
		var data []byte
		err := errors.New("cannot open the ISO")
		if iso != nil {
			data, err = slaxHookArchive(iso)
		}
		if err != nil {
			// Slax still boots without the layer on the cards it knows.
			log.Printf("Slax network drivers for %s: %v (virtio, vmxnet3 and Hyper-V cards will not work)", im.Name, err)
			data = cpioNewc(nil)
		}
		a.noteHTTP(r, im, "Loading the Slax network driver layer")
		http.ServeContent(w, r, "bootbeam-slax-hook.cpio", time.Time{}, bytes.NewReader(data))
		return
	}
	if im.NixLoop {
		if iso == nil {
			http.Error(w, "cannot open the ISO", http.StatusInternalServerError)
			return
		}
		what, build := "NixOS", nixHookArchive
		switch im.Distro {
		case mxDistro:
			what, build = "MX Linux", mxHookArchive
		case puppyDistro:
			what, build = puppyDistro, puppyHookArchive
		}
		data, err := build(iso)
		if err != nil {
			log.Printf("%s initrd layer for %s: %v", what, im.Name, err)
			http.Error(w, what+" initrd layer: "+err.Error(), http.StatusInternalServerError)
			return
		}
		a.noteHTTP(r, im, "Loading the "+what+" initrd layer")
		http.ServeContent(w, r, "bootbeam-loop-hook.cpio", time.Time{}, bytes.NewReader(data))
		return
	}
	if im.DebLoop {
		if iso == nil {
			http.Error(w, "cannot open the ISO", http.StatusInternalServerError)
			return
		}
		data, err := debHookArchive(iso)
		if err != nil {
			log.Printf("Debian initrd layer for %s: %v", im.Name, err)
			http.Error(w, "Debian initrd layer: "+err.Error(), http.StatusInternalServerError)
			return
		}
		a.noteHTTP(r, im, "Loading the Debian installer initrd layer")
		http.ServeContent(w, r, "bootbeam-debian-hook.cpio.gz", time.Time{}, bytes.NewReader(data))
		return
	}
	if im.SuseNFS {
		a.noteHTTP(r, im, "Loading the openSUSE NFS initrd layer")
		http.ServeContent(w, r, "bootbeam-opensuse-hook.cpio", time.Time{}, bytes.NewReader(suseHookArchive()))
		return
	}
	if im.ArchHook {
		a.noteHTTP(r, im, "Loading the ArchBang initrd hook")
		http.ServeContent(w, r, "bootbeam-archbang-hook.cpio", time.Time{}, bytes.NewReader(archBangHookArchive()))
		return
	}
	a.noteHTTP(r, im, "Loading the compatibility hook")
	http.ServeContent(w, r, "bootbeam-hook.cpio", time.Time{}, bytes.NewReader(hookArchive()))
}
