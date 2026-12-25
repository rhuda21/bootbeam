package main

import (
	"errors"
	"strings"
)

// MX Linux and antiX use their own live init, not Debian's live-boot. It looks
// for antiX/linuxfs on every disk and has no network code at all. Bootbeam adds
// an initrd layer with a script for the init's own extension point
// (/live/custom/<distro>/3.sh), the network drivers and NFS client of the kernel
// that is booting, taken from linuxfs, and the helper that NixOS uses to attach
// the ISO on the NFS export as a disk. Nothing is copied into RAM.

const (
	mxDistro = "MX Linux / antiX"
	mxKernel = "antiX/vmlinuz"
	mxInitrd = "antiX/initrd.gz"
	mxLinux  = "antiX/linuxfs"
)

const mxNote = "MX Linux needs Bootbeam's NFS share. Its boot system has no network code, so Bootbeam adds a small layer with the network drivers from the ISO and attaches the ISO as a disk. Nothing is copied into RAM."

// mxArgs reads the kernel arguments of the first entry in grub.cfg.
func mxArgs(cfg string) string {
	for _, ln := range strings.Split(cfg, "\n") {
		f := strings.Fields(ln)
		if len(f) < 2 || f[0] != "linux" || !strings.HasPrefix(f[1], "/antiX/") {
			continue
		}
		var keep []string
		for _, w := range f[2:] {
			if !strings.Contains(w, "$") {
				keep = append(keep, w)
			}
		}
		return strings.Join(keep, " ")
	}
	return "quiet nosplash"
}

func mxName(i *isoFS) string {
	// "MX-25.4_Xfce_x64 Infinity December 20, 2026"
	f := strings.Fields(i.readFile("version", 256))
	if len(f) == 0 {
		return ""
	}
	n := strings.TrimSuffix(f[0], "_x64")
	n = strings.NewReplacer("_", " ", "-", " ").Replace(n)
	return strings.Replace(n, "MX ", "MX Linux ", 1)
}

func mxHookArchive(iso *isoFS) ([]byte, error) {
	return loopLayer(iso, "MX Linux", mxKernel, mxLinux, buildMXArchive)
}

func buildMXArchive(mods []cpioFile, agent []byte) ([]byte, error) {
	if len(agent) == 0 {
		return nil, errors.New("this build of Bootbeam has no Linux helper built in")
	}
	script, err := hookFS.ReadFile("hook/mx-3.sh")
	if err != nil {
		return nil, err
	}
	files := []cpioFile{
		{Name: "live/custom/MX/3.sh", Mode: 0o100644, Data: script},
		{Name: "live/custom/antiX/3.sh", Mode: 0o100644, Data: script},
		{Name: "bootbeam/agent", Mode: 0o100755, Data: agent},
	}
	for _, m := range mods {
		m.Name = "bootbeam/" + m.Name
		files = append(files, m)
	}
	return gzipCpio(files)
}

// noLinuxAuto says why an image cannot use Bootbeam's automatic install, or "".
func noLinuxAuto(im *Image) string {
	switch {
	case im.PVE:
		return "automatic install is not available for Proxmox VE images"
	case im.Distro == suseInstallerDistro:
		return "automatic install is not available for the openSUSE installer (it needs AutoYaST)"
	case im.Distro == mxDistro:
		return "automatic install is not available for MX Linux and antiX"
	case im.Distro == slaxDistro, im.Distro == puppyDistro:
		return "automatic install is not available for " + im.Distro
	}
	return ""
}
