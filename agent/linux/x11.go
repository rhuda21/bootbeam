// X11 wire-protocol client for the Linux helper: screen capture and synthetic
// input without cgo, without libX11 and without external programs. That keeps
// the helper a single static file that runs in any live system.
package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	xGetImage           = 73
	xQueryExtension     = 98
	xGetKeyboardMapping = 101

	xtestKeyPress      = 2
	xtestKeyRelease    = 3
	xtestButtonPress   = 4
	xtestButtonRelease = 5
	xtestMotion        = 6

	zPixmap = 2
)

type keyPos struct {
	code  byte
	shift bool
}

type xconn struct {
	c    net.Conn
	r    *bufio.Reader
	root uint32
	w, h int

	depth byte
	bpp   byte

	keymap    map[uint32]keyPos
	shiftCode byte
	xtest     byte
}

func (x *xconn) Close() {
	if x != nil && x.c != nil {
		x.c.Close()
	}
}

// findX connects to the first usable local X server. A Wayland desktop usually
// still has Xwayland, whose root window only contains X11 programs; native
// Wayland windows do not show up there.
func findX() (*xconn, error) {
	var last error
	for _, d := range displayCandidates() {
		x, err := connectX(d)
		if err == nil {
			return x, nil
		}
		last = err
	}
	if last == nil {
		last = fmt.Errorf("no local X11 display found")
	}
	return nil, last
}

func displayCandidates() []string {
	var out []string
	if v := strings.TrimSpace(os.Getenv("DISPLAY")); v != "" {
		out = append(out, v)
	}
	socks, _ := filepath.Glob("/tmp/.X11-unix/X*")
	sort.Strings(socks)
	for _, s := range socks {
		if n := filepath.Base(s); strings.HasPrefix(n, "X") && len(n) > 1 {
			out = append(out, ":"+n[1:])
		}
	}
	if len(out) == 0 {
		out = []string{":0"}
	}
	return out
}

// localDisplayNumber turns ":0", ":0.0" or "unix:1" into "0"/"1". Remote
// displays (host:0) are not supported.
func localDisplayNumber(display string) (string, bool) {
	d := strings.TrimSpace(display)
	if !strings.HasPrefix(d, ":") && !strings.HasPrefix(d, "unix:") {
		return "", false
	}
	i := strings.LastIndexByte(d, ':')
	if i < 0 {
		return "", false
	}
	num := d[i+1:]
	if dot := strings.IndexByte(num, '.'); dot >= 0 {
		num = num[:dot]
	}
	if num == "" {
		return "", false
	}
	for _, r := range num {
		if r < '0' || r > '9' {
			return "", false
		}
	}
	return num, true
}

func connectX(display string) (*xconn, error) {
	num, ok := localDisplayNumber(display)
	if !ok {
		return nil, fmt.Errorf("%s: not a local display", display)
	}
	sock := "/tmp/.X11-unix/X" + num
	cookies := authCookies(num)
	// An empty cookie means "no authorization"; some servers allow that.
	cookies = append(cookies, xauthCookie{})
	// X servers listen on the filesystem path and, on Linux, also in the
	// abstract namespace ("@..." for Go). Some sandboxes only expose one of
	// them, so try both before giving up.
	var last error
	for _, addr := range []string{sock, "@" + sock} {
		for _, ck := range cookies {
			x, err := openX(addr, ck)
			if err == nil {
				return x, nil
			}
			last = err
		}
	}
	if last == nil {
		last = fmt.Errorf("%s: connection refused", display)
	}
	return nil, last
}

type xauthCookie struct {
	name string
	data []byte
}

func authCookies(display string) []xauthCookie {
	var cookies []xauthCookie
	seen := map[string]bool{}
	for _, p := range authFiles() {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		for _, e := range readXauthority(p) {
			if e.name != "MIT-MAGIC-COOKIE-1" {
				continue
			}
			if e.number != "" && e.number != display {
				continue
			}
			cookies = append(cookies, xauthCookie{name: e.name, data: e.data})
		}
	}
	return cookies
}

func authFiles() []string {
	var out []string
	if v := strings.TrimSpace(os.Getenv("XAUTHORITY")); v != "" {
		out = append(out, strings.Split(v, ":")...)
	}
	if h := os.Getenv("HOME"); h != "" {
		out = append(out, filepath.Join(h, ".Xauthority"))
	}
	out = append(out, "/root/.Xauthority", "/var/lib/lightdm/.Xauthority", "/var/run/lightdm/root/:0")
	patterns := []string{
		"/home/*/.Xauthority",
		"/run/user/*/gdm/Xauthority",
		"/run/user/*/lightdm/Xauthority",
		"/run/user/*/sddm/Xauthority",
		"/run/user/*/.mutter-Xwaylandauth.*",
		"/run/user/*/.Xauthority",
		"/run/user/*/xauth_*",
		"/var/run/sddm/xauth_*",
		"/run/sddm/xauth_*",
	}
	for _, pat := range patterns {
		m, _ := filepath.Glob(pat)
		sort.Strings(m)
		out = append(out, m...)
	}
	return out
}

type xauthEntry struct {
	number string
	name   string
	data   []byte
}

// readXauthority parses the standard $XAUTHORITY file (big-endian lengths).
func readXauthority(path string) []xauthEntry {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []xauthEntry
	for len(b) >= 2 {
		b = b[2:] // family
		read := func() ([]byte, bool) {
			if len(b) < 2 {
				return nil, false
			}
			n := int(binary.BigEndian.Uint16(b))
			b = b[2:]
			if n > len(b) {
				return nil, false
			}
			v := b[:n]
			b = b[n:]
			return v, true
		}
		addr, ok := read()
		if !ok {
			break
		}
		num, ok := read()
		if !ok {
			break
		}
		name, ok := read()
		if !ok {
			break
		}
		data, ok := read()
		if !ok {
			break
		}
		_ = addr
		out = append(out, xauthEntry{number: string(num), name: string(name), data: data})
	}
	return out
}

func openX(sock string, ck xauthCookie) (*xconn, error) {
	c, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err != nil {
		return nil, err
	}
	r := bufio.NewReader(c)
	var name []byte
	if ck.name != "" {
		name = []byte(ck.name)
	}
	req := make([]byte, 12+pad4(len(name))+pad4(len(ck.data)))
	req[0] = 'l' // little-endian client
	binary.LittleEndian.PutUint16(req[2:], 11)
	binary.LittleEndian.PutUint16(req[6:], uint16(len(name)))
	binary.LittleEndian.PutUint16(req[8:], uint16(len(ck.data)))
	copy(req[12:], name)
	copy(req[12+pad4(len(name)):], ck.data)

	c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write(req); err != nil {
		c.Close()
		return nil, err
	}
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	hdr := make([]byte, 8)
	if _, err := io.ReadFull(r, hdr); err != nil {
		c.Close()
		return nil, err
	}
	n := int(binary.LittleEndian.Uint16(hdr[6:])) * 4
	if n < 0 || n > 1<<20 {
		c.Close()
		return nil, fmt.Errorf("bad setup reply size %d", n)
	}
	data := make([]byte, n)
	if n > 0 {
		if _, err := io.ReadFull(r, data); err != nil {
			c.Close()
			return nil, err
		}
	}
	if hdr[0] != 1 {
		reason := ""
		if int(hdr[1]) <= len(data) {
			reason = strings.TrimSpace(string(data[:hdr[1]]))
		}
		c.Close()
		if reason == "" {
			reason = "the X server refused the connection"
		}
		return nil, fmt.Errorf("%s", reason)
	}
	if len(data) < 40 {
		c.Close()
		return nil, fmt.Errorf("short X setup reply")
	}

	vendorLen := int(binary.LittleEndian.Uint16(data[16:18]))
	formats := int(data[21])
	minKey := data[26]
	maxKey := data[27]

	o := (32 + pad4(vendorLen) + formats*8 + 3) &^ 3
	if o+40 > len(data) {
		c.Close()
		return nil, fmt.Errorf("short X setup reply")
	}
	root := binary.LittleEndian.Uint32(data[o:])
	w := int(binary.LittleEndian.Uint16(data[o+20:]))
	h := int(binary.LittleEndian.Uint16(data[o+22:]))
	rootDepth := data[o+38]

	// Find the bits per pixel that go with the root depth.
	p := 32 + pad4(vendorLen)
	bpp := byte(0)
	for i := 0; i < formats && p+8 <= len(data); i++ {
		if data[p] == rootDepth {
			bpp = data[p+1]
			break
		}
		p += 8
	}
	if bpp == 0 {
		switch rootDepth {
		case 16:
			bpp = 16
		case 8:
			bpp = 8
		default:
			bpp = 32
		}
	}

	x := &xconn{c: c, r: r, root: root, w: w, h: h, depth: rootDepth, bpp: bpp}
	if err := x.initXTEST(); err != nil {
		x.xtest = 0
	}
	if err := x.initKeymap(minKey, maxKey); err != nil {
		x.keymap = nil
	}
	return x, nil
}

func pad4(n int) int { return (n + 3) &^ 3 }

func (x *xconn) initXTEST() error {
	name := []byte("XTEST")
	req := make([]byte, 8+pad4(len(name)))
	req[0] = xQueryExtension
	binary.LittleEndian.PutUint16(req[2:], uint16(len(req)/4))
	binary.LittleEndian.PutUint16(req[4:], uint16(len(name)))
	copy(req[8:], name)
	rep, err := x.roundTrip(req)
	if err != nil {
		return err
	}
	if len(rep) < 10 || rep[8] == 0 {
		return fmt.Errorf("the X server has no XTEST extension")
	}
	x.xtest = rep[9]
	return nil
}

func (x *xconn) initKeymap(minKey, maxKey byte) error {
	count := int(maxKey-minKey) + 1
	if count <= 0 {
		return fmt.Errorf("empty keyboard mapping")
	}
	if count > 255 {
		count = 255
	}
	req := make([]byte, 8)
	req[0] = xGetKeyboardMapping
	binary.LittleEndian.PutUint16(req[2:], 2)
	req[4] = minKey
	req[5] = byte(count)
	rep, err := x.roundTrip(req)
	if err != nil {
		return err
	}
	if len(rep) < 32 {
		return fmt.Errorf("short keyboard mapping reply")
	}
	per := int(rep[1])
	n := int(binary.LittleEndian.Uint32(rep[4:8]))
	syms := rep[32:]
	if per <= 0 || n*4 > len(syms) {
		return fmt.Errorf("bad keyboard mapping reply")
	}
	x.keymap = make(map[uint32]keyPos)
	for kc := 0; kc*per < n; kc++ {
		for col := 0; col < per && col < 2; col++ {
			ks := binary.LittleEndian.Uint32(syms[(kc*per+col)*4:])
			if ks == 0 {
				continue
			}
			if _, ok := x.keymap[ks]; !ok {
				x.keymap[ks] = keyPos{code: byte(int(minKey) + kc), shift: col == 1}
			}
		}
	}
	if p, ok := x.keymap[0xffe1]; ok { // Shift_L
		x.shiftCode = p.code
	} else {
		x.shiftCode = 50
	}
	return nil
}

func (x *xconn) roundTrip(req []byte) ([]byte, error) {
	x.c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := x.c.Write(req); err != nil {
		return nil, err
	}
	x.c.SetReadDeadline(time.Now().Add(30 * time.Second))
	for {
		hdr := make([]byte, 32)
		if _, err := io.ReadFull(x.r, hdr); err != nil {
			return nil, err
		}
		switch hdr[0] {
		case 0: // error packet
			return nil, fmt.Errorf("X11 error %d (request opcode %d)", hdr[1], hdr[10])
		case 1: // reply
			n := int(binary.LittleEndian.Uint32(hdr[4:8])) * 4
			if n < 0 || n > 64<<20 {
				return nil, fmt.Errorf("bad X11 reply size %d", n)
			}
			data := make([]byte, n)
			if n > 0 {
				if _, err := io.ReadFull(x.r, data); err != nil {
					return nil, err
				}
			}
			return append(hdr, data...), nil
		case 35: // GenericEvent carries its own length
			n := int(binary.LittleEndian.Uint32(hdr[4:8])) * 4
			if n < 0 || n > 1<<20 {
				return nil, fmt.Errorf("bad X11 event size %d", n)
			}
			if n > 0 {
				if _, err := io.CopyN(io.Discard, x.r, int64(n)); err != nil {
					return nil, err
				}
			}
		default: // another event; its 32 bytes are already consumed
		}
	}
}

func (x *xconn) send(req []byte) error {
	x.c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err := x.c.Write(req)
	return err
}

// ping asks the server for a one-byte reply. It tells a live connection that
// refuses a particular request apart from one that has gone away.
func (x *xconn) ping() error {
	req := make([]byte, 4)
	req[0] = 43 // GetInputFocus
	binary.LittleEndian.PutUint16(req[2:], 1)
	_, err := x.roundTrip(req)
	return err
}

func (x *xconn) captureJPEG(maxW, quality int) ([]byte, int, int, error) {
	req := make([]byte, 20)
	req[0] = xGetImage
	req[1] = zPixmap
	binary.LittleEndian.PutUint16(req[2:], 5)
	binary.LittleEndian.PutUint32(req[4:], x.root)
	binary.LittleEndian.PutUint16(req[12:], uint16(x.w))
	binary.LittleEndian.PutUint16(req[14:], uint16(x.h))
	binary.LittleEndian.PutUint32(req[16:], 0xffffffff)
	rep, err := x.roundTrip(req)
	if err != nil {
		return nil, 0, 0, err
	}
	if len(rep) < 32 {
		return nil, 0, 0, fmt.Errorf("short screenshot reply")
	}
	data := rep[32:]
	rowBytes := (x.w*int(x.bpp) + 31) / 32 * 4
	need := rowBytes * x.h
	if len(data) < need {
		return nil, 0, 0, fmt.Errorf("short screenshot: %d of %d bytes", len(data), need)
	}
	dw, dh := x.w, x.h
	if maxW > 0 && dw > maxW {
		dw = maxW
		dh = x.h * maxW / x.w
		if dh < 1 {
			dh = 1
		}
	}
	img := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		row := data[(y*x.h/dh)*rowBytes:]
		di := y * img.Stride
		for xx := 0; xx < dw; xx++ {
			off := (xx * x.w / dw) * int(x.bpp) / 8
			r, g, b := x.pixelAt(row[off:])
			img.Pix[di] = r
			img.Pix[di+1] = g
			img.Pix[di+2] = b
			img.Pix[di+3] = 255
			di += 4
		}
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, 0, 0, err
	}
	return out.Bytes(), dw, dh, nil
}

func (x *xconn) pixelAt(p []byte) (byte, byte, byte) {
	switch x.bpp {
	case 32, 24:
		return p[2], p[1], p[0]
	case 16:
		v := uint16(p[0]) | uint16(p[1])<<8
		r := byte((v >> 11) & 0x1f)
		g := byte((v >> 5) & 0x3f)
		b := byte(v & 0x1f)
		return r<<3 | r>>2, g<<2 | g>>4, b<<3 | b>>2
	case 8:
		return p[0], p[0], p[0]
	}
	return 0, 0, 0
}

func (x *xconn) fakeInput(kind, detail byte, px, py int) error {
	if x.xtest == 0 {
		return fmt.Errorf("the X server has no XTEST extension")
	}
	if px < -32768 {
		px = -32768
	}
	if px > 32767 {
		px = 32767
	}
	if py < -32768 {
		py = -32768
	}
	if py > 32767 {
		py = 32767
	}
	req := make([]byte, 36)
	req[0] = x.xtest
	req[1] = 2 // FakeInput
	binary.LittleEndian.PutUint16(req[2:], 9)
	req[4] = kind
	req[5] = detail
	binary.LittleEndian.PutUint32(req[12:], x.root)
	binary.LittleEndian.PutUint16(req[24:], uint16(int16(px)))
	binary.LittleEndian.PutUint16(req[26:], uint16(int16(py)))
	return x.send(req)
}

func (x *xconn) moveMouse(px, py int) error {
	return x.fakeInput(xtestMotion, 0, px, py)
}

func (x *xconn) click(px, py int, button string) error {
	detail := byte(1)
	switch button {
	case "right":
		detail = 3
	case "middle":
		detail = 2
	}
	if err := x.moveMouse(px, py); err != nil {
		return err
	}
	if err := x.fakeInput(xtestButtonPress, detail, px, py); err != nil {
		return err
	}
	return x.fakeInput(xtestButtonRelease, detail, px, py)
}

func (x *xconn) wheel(px, py, amount int) error {
	if amount == 0 {
		amount = 1
	}
	button := byte(4) // wheel up
	if amount < 0 {
		button = 5
		amount = -amount
	}
	if amount > 10 {
		amount = 10
	}
	if err := x.moveMouse(px, py); err != nil {
		return err
	}
	for i := 0; i < amount; i++ {
		if err := x.fakeInput(xtestButtonPress, button, px, py); err != nil {
			return err
		}
		if err := x.fakeInput(xtestButtonRelease, button, px, py); err != nil {
			return err
		}
	}
	return nil
}

var keySyms = map[string]uint32{
	"enter": 0xff0d, "return": 0xff0d, "tab": 0xff09, "esc": 0xff1b,
	"escape": 0xff1b, "backspace": 0xff08, "delete": 0xffff, "insert": 0xff63,
	"up": 0xff52, "down": 0xff54, "left": 0xff51, "right": 0xff53,
	"home": 0xff50, "end": 0xff57, "pageup": 0xff55, "pagedown": 0xff56,
	"space": 0x20, "shift": 0xffe1, "ctrl": 0xffe3, "alt": 0xffe9,
	"win": 0xffeb, "super": 0xffeb,
	"f1": 0xffbe, "f2": 0xffbf, "f3": 0xffc0, "f4": 0xffc1,
	"f5": 0xffc2, "f6": 0xffc3, "f7": 0xffc4, "f8": 0xffc5,
	"f9": 0xffc6, "f10": 0xffc7, "f11": 0xffc8, "f12": 0xffc9,
}

func (x *xconn) pressKey(name string) error {
	ks, ok := keySyms[strings.ToLower(strings.TrimSpace(name))]
	if !ok {
		return fmt.Errorf("unknown key %q", name)
	}
	return x.tapKeysym(ks)
}

func (x *xconn) tapKeysym(ks uint32) error {
	if x.keymap == nil {
		return fmt.Errorf("the keyboard layout is not available")
	}
	p, ok := x.keymap[ks]
	if !ok {
		return fmt.Errorf("this keyboard layout has no key for keysym 0x%x", ks)
	}
	return x.tapKey(p)
}

func (x *xconn) tapKey(p keyPos) error {
	if p.shift && x.shiftCode != 0 {
		if err := x.fakeInput(xtestKeyPress, x.shiftCode, 0, 0); err != nil {
			return err
		}
	}
	if err := x.fakeInput(xtestKeyPress, p.code, 0, 0); err != nil {
		return err
	}
	if err := x.fakeInput(xtestKeyRelease, p.code, 0, 0); err != nil {
		return err
	}
	if p.shift && x.shiftCode != 0 {
		return x.fakeInput(xtestKeyRelease, x.shiftCode, 0, 0)
	}
	return nil
}

// typeText types ASCII with the right shift state. Live installers only ask
// for simple text (paths, host names, passwords), so other runes are skipped.
func (x *xconn) typeText(s string) error {
	for _, r := range s {
		var ks uint32
		switch r {
		case '\n', '\r':
			ks = 0xff0d
		case '\t':
			ks = 0xff09
		default:
			if r < 0x20 || r > 0x7e {
				continue
			}
			ks = uint32(r)
		}
		if err := x.tapKeysym(ks); err != nil {
			return err
		}
	}
	return nil
}
