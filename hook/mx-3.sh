# Bootbeam: attach the network ISO as a disk (MX Linux and antiX).
#
# The live init sources /live/custom/<distro>/3.sh right before it looks for the
# disk with the live system. Its initrd has no network drivers and no NFS
# client, so both come from the tree Bootbeam adds in /bootbeam. The helper then
# sets up the network, mounts Bootbeam's NFS export and attaches the ISO file on
# it as a loop disk. This file runs inside the init: it must never exit.

bootbeam_attach() {
	local f alias n=0 before after d
	modprobe -q -a loop isofs 2>/dev/null
	while [ "$n" -lt 20 ]; do
		for f in $(find /sys/devices -name modalias 2>/dev/null); do
			alias=$(cat "$f" 2>/dev/null)
			[ -n "$alias" ] && modprobe -d /bootbeam -q "$alias" 2>/dev/null
		done
		for d in /sys/class/net/*/device; do
			[ -e "$d" ] && break 2
		done
		n=$((n + 1))
		sleep 1
	done
	modprobe -d /bootbeam nfsv3 >/bootbeam.log 2>&1
	/bootbeam/agent nixboot >>/bootbeam.log 2>&1 || return 1
	for d in /sys/block/loop*; do
		grep -q bootbeam-image "$d/loop/backing_file" 2>/dev/null || continue
		# Loop disks are left out of the init's search, so name this one.
		BOOT_ID=name=${d##*/}
		return 0
	done
	return 1
}

if grep -q "bootbeam.nfsroot=" /proc/cmdline; then
	bootbeam_attach || cat /bootbeam.log >&2
fi
