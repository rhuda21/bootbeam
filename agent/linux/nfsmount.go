package main

import (
	"fmt"
	"os"
	"strings"
	"syscall"
)

// runNFSMount is the "nfsmount" mode of the Linux helper binary. The ArchBang
// initrd hook uses it to mount Bootbeam's read-only NFS export before archiso
// starts; ArchBang's initramfs has no mount.nfs helper.
func runNFSMount(args []string) int {
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: bootbeam-agent nfsmount host:/export mountpoint")
		return 2
	}
	source, target := args[0], args[1]
	i := strings.Index(source, ":/")
	if i <= 0 || i+2 > len(source) {
		fmt.Fprintf(os.Stderr, "nfsmount: invalid NFS root %q\n", source)
		return 2
	}
	host := source[:i]
	if err := os.MkdirAll(target, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "nfsmount: create %s: %v\n", target, err)
		return 1
	}
	// The kernel NFS client parses these text options directly. nolock avoids
	// needing lockd/statd in the initramfs; addr= keeps a numeric server from
	// waiting on DNS, which is not configured yet.
	opts := "ro,nolock,vers=3,proto=tcp,mountproto=tcp,addr=" + host
	if err := syscall.Mount(source, target, "nfs", syscall.MS_RDONLY, opts); err != nil {
		fmt.Fprintf(os.Stderr, "nfsmount: mount %s on %s: %v\n", source, target, err)
		return 1
	}
	return 0
}
