package main

import "strings"

// Installing Linux to a virtual disk. iPXE attaches the disk assigned to the
// computer over iSCSI and leaves its details in memory (the iBFT table). The
// installer logs in again from that table, and the system it installs does the
// same on every start.

// anacondaInstaller reports whether an image is a Fedora or RHEL family
// installer. Their live systems and the other distributions are not covered.
func anacondaInstaller(im *Image) bool {
	return im != nil && im.Mode == "linux" && strings.Contains(im.Args, "inst.repo=")
}

// installsToSAN reports whether the computer's assigned virtual disk is
// attached before this image starts.
func installsToSAN(im *Image) bool {
	return im != nil && im.Mode == "wimboot" || anacondaInstaller(im)
}

// withSANDisk returns a copy of the image that starts with an assigned disk
// attached. rd.iscsi.firmware makes the installer's initrd log in to the disk
// described by the iBFT, so it is there before a kickstart file is read.
func withSANDisk(im *Image) *Image {
	if !anacondaInstaller(im) {
		return im
	}
	c := *im
	c.sanDisk = true
	c.Args = insertLinuxArgs(c.Args, "rd.iscsi.firmware=1")
	if c.NFSArgs != "" {
		c.NFSArgs = insertLinuxArgs(c.NFSArgs, "rd.iscsi.firmware=1")
	}
	return &c
}

// kickstartSANDisk limits an automatic install to Bootbeam's virtual disk. If
// it is not connected the included file is missing and the installer stops with
// an error, so a disk inside the computer is never erased instead.
const kickstartSANDisk = `%include /tmp/bootbeam-disk.ks
%pre --erroronfail
udevadm settle --timeout=30
for p in /dev/disk/by-path/*iscsi-iqn.2026-12.com.bootbeam:*-lun-*; do
  case "$p" in *-part*) continue ;; esac
  [ -b "$p" ] || continue
  d=$(basename "$(readlink -f "$p")")
  cat > /tmp/bootbeam-disk.ks <<EOF
ignoredisk --only-use=$d
zerombr
clearpart --all --initlabel --drives=$d
bootloader --location=mbr --boot-drive=$d
EOF
  exit 0
done
echo "Bootbeam: the virtual disk assigned to this computer is not connected"
exit 1
%end
`
