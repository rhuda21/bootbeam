package main

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// runNixBoot is the "nixboot" mode of the Linux helper. Bootbeam's NixOS initrd
// layer starts it from a systemd unit before the initrd waits for the disk that
// carries the ISO's label. NixOS's initrd has no DHCP client and no NFS client,
// so this does the whole job with plain system calls:
//
//  1. load the NFS client modules shipped next to this binary (insmod),
//  2. give the network card the address iPXE already got by DHCP,
//  3. mount Bootbeam's NFS export,
//  4. attach the ISO file inside it as a read-only loop device with a 2048-byte
//     block size. The kernel announces the new disk to udev, which creates
//     /dev/disk/by-label/<ISO label>; from there the boot is the same as from a
//     CD.
func runNixBoot() int {
	say := func(f string, a ...any) {
		msg := "Bootbeam: " + fmt.Sprintf(f, a...)
		fmt.Println(msg)
		if k, err := os.OpenFile("/dev/kmsg", os.O_WRONLY, 0); err == nil {
			k.WriteString(msg + "\n")
			k.Close()
		}
	}
	raw, _ := os.ReadFile("/proc/cmdline")
	cl := parseCmdline(string(raw))
	root := cl["bootbeam.nfsroot"]
	if root == "" {
		say("no bootbeam.nfsroot on the kernel command line; nothing to do")
		return 1
	}
	host := root
	if i := strings.Index(root, ":/"); i > 0 {
		host = root[:i]
	}

	// The remote helper's systemd unit (added to the kernel line by Bootbeam)
	// starts /run/bootbeam-agent when it exists and downloads it with curl
	// otherwise, and NixOS's units have no curl. /run survives the switch to
	// the real system, so leave a copy here.
	if self, err := os.ReadFile("/bootbeam/agent"); err == nil {
		os.WriteFile("/run/bootbeam-agent", self, 0o755)
	}

	// Modules. loop and isofs may not be loaded yet; a failure here is not
	// fatal because the kernel may have them built in.
	for _, m := range []string{"loop", "isofs"} {
		modprobe(m)
	}
	files, _ := filepath.Glob("/bootbeam/mods/*")
	sort.Strings(files)
	for _, f := range files {
		if err := insmod(f); err != nil {
			say("insmod %s: %v", filepath.Base(f), err)
		}
	}

	// Network.
	iface := waitNIC(cl["bootbeam.mac"], 60*time.Second)
	if iface == "" {
		say("no network card found (NixOS's initrd only carries virtio-net and vmxnet3)")
		return 1
	}
	if err := configureIPv4(iface, cl["bootbeam.ip"], cl["bootbeam.mask"], cl["bootbeam.gw"]); err != nil {
		say("network setup on %s: %v", iface, err)
		return 1
	}
	say("network is up on %s as %s", iface, cl["bootbeam.ip"])

	// Give the new interface a moment (link negotiation), then mount NFS.
	var err error
	mnt := "/run/bootbeam-iso"
	os.MkdirAll(mnt, 0o755)
	for try := 0; try < 20; try++ {
		opts := "ro,nolock,vers=3,proto=tcp,mountproto=tcp,addr=" + host
		if err = syscall.Mount(root, mnt, "nfs", syscall.MS_RDONLY, opts); err == nil {
			break
		}
		time.Sleep(time.Second)
	}
	if err != nil {
		say("NFS mount of %s: %v", root, err)
		return 1
	}
	dev, err := attachLoop(filepath.Join(mnt, ".bootbeam-image.iso"))
	if err != nil {
		say("attaching the ISO as a disk: %v", err)
		return 1
	}
	say("the ISO is attached as %s", dev)
	return 0
}

// parseCmdline splits /proc/cmdline into key=value pairs (a bare word maps to "").
func parseCmdline(s string) map[string]string {
	m := map[string]string{}
	for _, w := range strings.Fields(s) {
		k, v, _ := strings.Cut(w, "=")
		m[k] = v
	}
	return m
}

func findTool(name string) string {
	for _, d := range []string{"/bin", "/sbin", "/usr/bin", "/usr/sbin"} {
		if p := filepath.Join(d, name); fileExists(p) {
			return p
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	// NixOS's initrd keeps its tools in the store.
	if m, _ := filepath.Glob("/nix/store/*kmod*/bin/" + name); len(m) > 0 {
		return m[0]
	}
	if m, _ := filepath.Glob("/nix/store/*/bin/" + name); len(m) > 0 {
		return m[0]
	}
	return ""
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func modprobe(name string) {
	if t := findTool("modprobe"); t != "" {
		exec.Command(t, "-b", name).Run()
	}
}

func insmod(file string) error {
	t := findTool("insmod")
	if t == "" {
		return fmt.Errorf("no insmod found in the initrd")
	}
	out, err := exec.Command(t, file).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(msg, "File exists") { // already loaded or built in
			return nil
		}
		return fmt.Errorf("%v: %s", err, msg)
	}
	return nil
}

// waitNIC returns the name of the interface with the given MAC, or the first
// physical one when no MAC is known.
func waitNIC(mac string, wait time.Duration) string {
	mac = strings.ToLower(mac)
	end := time.Now().Add(wait)
	for {
		ents, _ := os.ReadDir("/sys/class/net")
		for _, e := range ents {
			n := e.Name()
			if n == "lo" {
				continue
			}
			addr, _ := os.ReadFile("/sys/class/net/" + n + "/address")
			if mac != "" {
				if strings.EqualFold(strings.TrimSpace(string(addr)), mac) {
					return n
				}
			} else if fileExists("/sys/class/net/" + n + "/device") {
				return n
			}
		}
		if time.Now().After(end) {
			return ""
		}
		time.Sleep(500 * time.Millisecond)
	}
}

const (
	siocSIFADDR    = 0x8916
	siocSIFNETMASK = 0x891c
	siocSIFFLAGS   = 0x8914
	siocGIFFLAGS   = 0x8913
	siocADDRT      = 0x890b
	iffUp          = 0x1
	rtfUp          = 0x1
	rtfGateway     = 0x2
)

// ifreqAddr builds a struct ifreq holding an AF_INET address.
func ifreqAddr(name string, ip net.IP) []byte {
	b := make([]byte, 40)
	copy(b, name)
	binary.LittleEndian.PutUint16(b[16:], syscall.AF_INET)
	copy(b[20:24], ip.To4())
	return b
}

// rtentryGateway builds a struct rtentry (64-bit layout) for a default route.
func rtentryGateway(gw net.IP) []byte {
	b := make([]byte, 128)
	binary.LittleEndian.PutUint16(b[8:], syscall.AF_INET)  // rt_dst 0.0.0.0
	binary.LittleEndian.PutUint16(b[24:], syscall.AF_INET) // rt_gateway
	copy(b[28:32], gw.To4())
	binary.LittleEndian.PutUint16(b[40:], syscall.AF_INET) // rt_genmask 0.0.0.0
	binary.LittleEndian.PutUint16(b[56:], rtfUp|rtfGateway)
	return b
}

func ioctl(fd int, req uintptr, p unsafe.Pointer) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(p)); e != 0 {
		return e
	}
	return nil
}

func configureIPv4(iface, ipS, maskS, gwS string) error {
	ip := net.ParseIP(ipS).To4()
	if ip == nil {
		return fmt.Errorf("bad address %q from iPXE", ipS)
	}
	mask := net.ParseIP(maskS).To4()
	if mask == nil {
		mask = net.IPv4(255, 255, 255, 0).To4()
	}
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	a := ifreqAddr(iface, ip)
	if err := ioctl(fd, siocSIFADDR, unsafe.Pointer(&a[0])); err != nil {
		return fmt.Errorf("set address: %w", err)
	}
	m := ifreqAddr(iface, mask)
	if err := ioctl(fd, siocSIFNETMASK, unsafe.Pointer(&m[0])); err != nil {
		return fmt.Errorf("set netmask: %w", err)
	}
	f := make([]byte, 40)
	copy(f, iface)
	if err := ioctl(fd, siocGIFFLAGS, unsafe.Pointer(&f[0])); err != nil {
		return fmt.Errorf("read flags: %w", err)
	}
	flags := binary.LittleEndian.Uint16(f[16:]) | iffUp
	binary.LittleEndian.PutUint16(f[16:], flags)
	if err := ioctl(fd, siocSIFFLAGS, unsafe.Pointer(&f[0])); err != nil {
		return fmt.Errorf("bring up: %w", err)
	}
	if gw := net.ParseIP(gwS).To4(); gw != nil && !gw.Equal(net.IPv4zero) {
		r := rtentryGateway(gw)
		if err := ioctl(fd, siocADDRT, unsafe.Pointer(&r[0])); err != nil {
			return fmt.Errorf("default route: %w", err) // the server is usually on the same subnet
		}
	}
	return nil
}

const (
	loopCtlGetFree = 0x4c82
	loopSetFD      = 0x4c00
	loopSetStatus  = 0x4c04
	loopConfigure  = 0x4c0a
	loFlagsRO      = 1
)

// loopConfigBytes builds struct loop_config: fd, block size, then a
// loop_info64 whose only content is the read-only flag and the file name.
func loopConfigBytes(fd uint32, blockSize uint32, name string) []byte {
	b := make([]byte, 304)
	binary.LittleEndian.PutUint32(b[0:], fd)
	binary.LittleEndian.PutUint32(b[4:], blockSize)
	info := b[8:]
	binary.LittleEndian.PutUint32(info[52:], loFlagsRO) // lo_flags
	copy(info[56:119], name)                            // lo_file_name[64]
	return b
}

func attachLoop(file string) (string, error) {
	backing, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer backing.Close()
	var lastErr error
	for try := 0; try < 20; try++ {
		ctl, err := os.OpenFile("/dev/loop-control", os.O_RDWR, 0)
		if err != nil {
			lastErr = err // the loop module may still be coming up
			time.Sleep(500 * time.Millisecond)
			continue
		}
		n, _, e := syscall.Syscall(syscall.SYS_IOCTL, ctl.Fd(), loopCtlGetFree, 0)
		ctl.Close()
		if e != 0 {
			lastErr = e
			time.Sleep(500 * time.Millisecond)
			continue
		}
		dev := fmt.Sprintf("/dev/loop%d", int(n))
		ld, err := os.OpenFile(dev, os.O_RDWR, 0)
		if err != nil {
			lastErr = err
			time.Sleep(500 * time.Millisecond)
			continue
		}
		cfg := loopConfigBytes(uint32(backing.Fd()), 2048, filepath.Base(file))
		err = ioctl(int(ld.Fd()), loopConfigure, unsafe.Pointer(&cfg[0]))
		if err != nil { // before Linux 5.8: set the file, then the flags
			if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, ld.Fd(), loopSetFD, backing.Fd()); e == 0 {
				st := cfg[8:]
				err = ioctl(int(ld.Fd()), loopSetStatus, unsafe.Pointer(&st[0]))
			}
		}
		ld.Close()
		if err == nil {
			return dev, nil
		}
		lastErr = err
		time.Sleep(500 * time.Millisecond)
	}
	return "", lastErr
}
