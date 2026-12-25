package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// "debboot" mode of the Linux helper: Bootbeam's layer for the Debian installer
// disc starts it from /lib/debian-installer-startup.d before the installer's
// main menu. The installer kernel of Debian and Kali has no NFS client, so the
// ISO is handed over as a network block device instead:
//
//  1. load the nbd module (and its dependencies) from /bootbeam/mods, which come
//     from the disc's own kernel packages,
//  2. load the driver of every network card found, matching each device's
//     modalias against the aliases in /bootbeam/mods/index,
//  3. give the card the address iPXE already got,
//  4. start a background process ("debboot-nbd") that gives the kernel one end
//     of a socket pair as the NBD connection to /dev/nbd0 and answers the
//     kernel's read requests itself, by asking Bootbeam's web server for byte
//     ranges of the ISO.
//
// The installer then uses /dev/nbd0 as its CD-ROM.
//
// It is an init function so that the rest of the helper is untouched.
func init() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "debboot":
			os.Exit(runDebBoot())
		case "debboot-nbd":
			if len(os.Args) > 2 {
				os.Exit(runDebNBD(os.Args[2]))
			}
			os.Exit(2)
		}
	}
}

type debModEntry struct {
	deps    []string
	aliases []string
}

func readDebIndex() (map[string]*debModEntry, []string) {
	idx := map[string]*debModEntry{}
	raw, _ := os.ReadFile("/bootbeam/mods/index")
	for _, ln := range strings.Split(string(raw), "\n") {
		f := strings.Split(ln, "\t")
		if len(f) < 3 {
			continue
		}
		e := &debModEntry{aliases: strings.Fields(f[2])}
		if f[1] != "" {
			e.deps = strings.Split(f[1], ",")
		}
		idx[f[0]] = e
	}
	b, _ := os.ReadFile("/bootbeam/mods/base")
	return idx, strings.Fields(string(b))
}

// globMatch matches a modalias pattern ('*' and '?').
func globMatch(pat, s string) bool {
	p, i := 0, 0
	star, mark := -1, 0
	for i < len(s) {
		switch {
		case p < len(pat) && (pat[p] == '?' || pat[p] == s[i]):
			p++
			i++
		case p < len(pat) && pat[p] == '*':
			star, mark = p, i
			p++
		case star >= 0:
			p = star + 1
			mark++
			i = mark
		default:
			return false
		}
	}
	for p < len(pat) && pat[p] == '*' {
		p++
	}
	return p == len(pat)
}

func deviceAliases() []string {
	var out []string
	files, _ := filepath.Glob("/sys/bus/*/devices/*/modalias")
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil {
			out = append(out, strings.TrimSpace(string(b)))
		}
	}
	return out
}

func debSay(f string, a ...any) {
	msg := "Bootbeam: " + fmt.Sprintf(f, a...)
	fmt.Println(msg)
	if k, err := os.OpenFile("/dev/kmsg", os.O_WRONLY, 0); err == nil {
		k.WriteString(msg + "\n")
		k.Close()
	}
}

func runDebBoot() int {
	say := debSay
	raw, _ := os.ReadFile("/proc/cmdline")
	cl := parseCmdline(string(raw))
	isoURL := cl["bootbeam.iso"]
	if isoURL == "" {
		return 0 // not booted by Bootbeam: leave the installer alone
	}
	idx, base := readDebIndex()
	loaded := map[string]bool{}
	var load func(n string)
	load = func(n string) {
		if loaded[n] {
			return
		}
		loaded[n] = true
		if e := idx[n]; e != nil {
			for _, d := range e.deps {
				load(d)
			}
		}
		if err := insmod("/bootbeam/mods/" + n + ".ko"); err != nil {
			say("insmod %s: %v", n, err)
		}
	}
	for _, n := range base {
		load(n)
	}

	// Network card: load drivers for what is plugged in; a driver may create
	// more devices (virtio_pci creates virtio devices), so look again.
	iface := ""
	end := time.Now().Add(60 * time.Second)
	for iface == "" && time.Now().Before(end) {
		for _, al := range deviceAliases() {
			for n, e := range idx {
				if loaded[n] {
					continue
				}
				for _, pat := range e.aliases {
					if globMatch(pat, al) {
						load(n)
						break
					}
				}
			}
		}
		iface = waitNIC(cl["bootbeam.mac"], 3*time.Second)
	}
	if iface == "" {
		say("no network card found; the drivers on the disc did not match this card")
		return 1
	}
	if err := configureIPv4(iface, cl["bootbeam.ip"], cl["bootbeam.mask"], cl["bootbeam.gw"]); err != nil {
		say("network setup on %s: %v", iface, err)
		return 1
	}
	say("network is up on %s as %s", iface, cl["bootbeam.ip"])

	// The block device is served by a separate process that keeps running
	// after the installer's startup script has finished.
	self, _ := os.Executable()
	cmd := exec.Command(self, "debboot-nbd", isoURL)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		say("cannot start the disc service: %v", err)
		return 1
	}
	go cmd.Wait()
	for try := 0; try < 120; try++ {
		if b, err := os.ReadFile("/sys/block/nbd0/size"); err == nil {
			if n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); n > 0 {
				say("the disc is attached as /dev/nbd0 (%d MB)", n/2048)
				// The installer's own detection does not look at a network
				// block device, but it accepts a disc that is already mounted.
				os.MkdirAll("/cdrom", 0o755)
				var merr error
				for m := 0; m < 10; m++ {
					if merr = syscall.Mount("/dev/nbd0", "/cdrom", "iso9660", syscall.MS_RDONLY, ""); merr == nil {
						say("the disc is mounted at /cdrom")
						break
					}
					time.Sleep(500 * time.Millisecond)
				}
				if merr != nil {
					say("mounting the disc at /cdrom: %v", merr)
					return 1
				}
				return 0
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	say("the disc did not appear as /dev/nbd0")
	return 1
}

const (
	nbdSetSock       = 0xab00
	nbdSetBlksize    = 0xab01
	nbdDoIt          = 0xab03
	nbdClearSock     = 0xab04
	nbdSetSizeBlocks = 0xab07
	nbdSetFlags      = 0xab0a

	nbdRequestMagic = 0x25609513
	nbdReplyMagic   = 0x67446698
	nbdCmdRead      = 0
	nbdCmdDisc      = 2

	nbdBlock = 2048
	nbdChunk = 1 << 20
)

// runDebNBD runs in the background for as long as the installer uses the disc.
func runDebNBD(isoURL string) int {
	client := &http.Client{Timeout: 60 * time.Second}
	var size int64
	for try := 0; try < 10 && size == 0; try++ {
		resp, err := client.Head(isoURL)
		if err == nil {
			resp.Body.Close()
			size = resp.ContentLength
		}
		if size <= 0 {
			time.Sleep(time.Second)
		}
	}
	if size <= 0 {
		debSay("cannot read the size of %s", isoURL)
		return 1
	}
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		debSay("socketpair: %v", err)
		return 1
	}
	kernelEnd, ourEnd := pair[0], pair[1]
	dev, err := os.OpenFile("/dev/nbd0", os.O_RDWR, 0)
	if err != nil {
		debSay("opening /dev/nbd0: %v", err)
		return 1
	}
	ctl := func(req uintptr, arg uintptr) error {
		if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, dev.Fd(), req, arg); e != 0 {
			return e
		}
		return nil
	}
	syscall.Syscall(syscall.SYS_IOCTL, dev.Fd(), nbdClearSock, 0)
	for _, step := range []struct {
		name string
		req  uintptr
		arg  uintptr
	}{
		{"block size", nbdSetBlksize, nbdBlock},
		{"size", nbdSetSizeBlocks, uintptr(size / nbdBlock)},
		{"socket", nbdSetSock, uintptr(kernelEnd)},
		{"flags", nbdSetFlags, 3}, // has flags + read only
	} {
		if err := ctl(step.req, step.arg); err != nil {
			debSay("nbd %s: %v", step.name, err)
			return 1
		}
	}
	// The kernel now reads from kernelEnd; DO_IT only returns on disconnect.
	go func() {
		ctl(nbdDoIt, 0)
		os.Exit(0)
	}()

	conn := os.NewFile(uintptr(ourEnd), "nbd")
	cache := newChunkCache(client, isoURL, size)
	req := make([]byte, 28)
	for {
		if _, err := io.ReadFull(conn, req); err != nil {
			return 0
		}
		if binary.BigEndian.Uint32(req[0:]) != nbdRequestMagic {
			debSay("bad request from the kernel")
			return 1
		}
		typ := binary.BigEndian.Uint16(req[6:])
		handle := req[8:16]
		off := int64(binary.BigEndian.Uint64(req[16:]))
		n := int(binary.BigEndian.Uint32(req[24:]))
		if typ == nbdCmdDisc {
			return 0
		}
		reply := make([]byte, 16, 16+n)
		binary.BigEndian.PutUint32(reply[0:], nbdReplyMagic)
		copy(reply[8:], handle)
		if typ != nbdCmdRead {
			binary.BigEndian.PutUint32(reply[4:], 1) // EPERM: read-only
			conn.Write(reply)
			continue
		}
		data, err := cache.read(off, n)
		if err != nil {
			binary.BigEndian.PutUint32(reply[4:], 5) // EIO
			conn.Write(reply)
			debSay("reading the ISO at %d: %v", off, err)
			continue
		}
		conn.Write(append(reply, data...))
	}
}

// chunkCache fetches the ISO in 1 MB pieces with HTTP range requests and keeps
// the last few.
type chunkCache struct {
	client *http.Client
	url    string
	size   int64
	keys   []int64
	data   map[int64][]byte
}

func newChunkCache(c *http.Client, url string, size int64) *chunkCache {
	return &chunkCache{client: c, url: url, size: size, data: map[int64][]byte{}}
}

func (c *chunkCache) chunk(i int64) ([]byte, error) {
	if b, ok := c.data[i]; ok {
		return b, nil
	}
	start := i * nbdChunk
	end := start + nbdChunk - 1
	if end >= c.size {
		end = c.size - 1
	}
	var last error
	for try := 0; try < 5; try++ {
		req, _ := http.NewRequest("GET", c.url, nil)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
		resp, err := c.client.Do(req)
		if err == nil {
			b, rerr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusPartialContent && rerr == nil && int64(len(b)) == end-start+1 {
				c.data[i] = b
				c.keys = append(c.keys, i)
				if len(c.keys) > 16 {
					delete(c.data, c.keys[0])
					c.keys = c.keys[1:]
				}
				return b, nil
			}
			last = fmt.Errorf("HTTP %d, %d bytes, %v", resp.StatusCode, len(b), rerr)
		} else {
			last = err
		}
		time.Sleep(time.Second)
	}
	return nil, last
}

func (c *chunkCache) read(off int64, n int) ([]byte, error) {
	out := make([]byte, 0, n)
	for n > 0 {
		i := off / nbdChunk
		b, err := c.chunk(i)
		if err != nil {
			return nil, err
		}
		in := int(off - i*nbdChunk)
		take := len(b) - in
		if take > n {
			take = n
		}
		if take <= 0 {
			return nil, io.ErrUnexpectedEOF
		}
		out = append(out, b[in:in+take]...)
		off += int64(take)
		n -= take
	}
	return out, nil
}
