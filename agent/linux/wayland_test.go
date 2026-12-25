package main

import (
	"bufio"
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWaylandMessageEncoding(t *testing.T) {
	m := (&wlMsg{}).Uint(7).Int(-2).String("hi").String("").Fixed(1.5)
	a := &wlArgs{b: append([]byte(nil), m.b...)}
	if got := a.Uint(); got != 7 {
		t.Fatalf("uint = %d", got)
	}
	if got := a.Int(); got != -2 {
		t.Fatalf("int = %d", got)
	}
	if got := a.String(); got != "hi" {
		t.Fatalf("string = %q", got)
	}
	if got := a.String(); got != "" {
		t.Fatalf("empty string = %q", got)
	}
	if got := a.Fixed(); got != 1.5 {
		t.Fatalf("fixed = %v", got)
	}
	if len(a.b) != 0 {
		t.Fatalf("%d bytes left over", len(a.b))
	}
	// 4+4 + 8 + 8 + 4 = 28 bytes.
	if len(m.b) != 28 {
		t.Fatalf("encoded length = %d, want 28", len(m.b))
	}
	// A truncated string must not panic.
	bad := &wlArgs{b: []byte{200, 0, 0, 0, 'a'}}
	if got := bad.String(); got != "" {
		t.Fatalf("truncated string = %q", got)
	}
}

func TestWaylandDesktopBounds(t *testing.T) {
	mk := func(x, y, w, h, scale, transform int, lx, ly, lw, lh int, logical bool) *wlOutput {
		return &wlOutput{
			x: x, y: y, w: w, h: h, scale: scale, transform: transform,
			lx: lx, ly: ly, lw: lw, lh: lh, hasLogical: logical,
		}
	}
	cases := []struct {
		name             string
		outs             []*wlOutput
		minX, minY, w, h int
	}{
		{
			name: "two xdg outputs",
			outs: []*wlOutput{
				mk(0, 0, 1920, 1080, 1, 0, 0, 0, 1920, 1080, true),
				mk(1920, 0, 1280, 720, 1, 0, 1920, 0, 1280, 720, true),
			},
			minX: 0, minY: 0, w: 3200, h: 1080,
		},
		{
			name: "negative position and gap",
			outs: []*wlOutput{
				mk(0, 0, 1280, 1024, 1, 0, -1280, 200, 1280, 1024, true),
				mk(0, 0, 1920, 1080, 1, 0, 0, 0, 1920, 1080, true),
			},
			minX: -1280, minY: 0, w: 3200, h: 1224,
		},
		{
			name: "fallback uses mode and scale",
			outs: []*wlOutput{
				mk(100, 50, 3840, 2160, 2, 0, 0, 0, 0, 0, false),
			},
			minX: 100, minY: 50, w: 1920, h: 1080,
		},
		{
			name: "fallback rotates",
			outs: []*wlOutput{
				mk(0, 0, 1920, 1080, 1, 1, 0, 0, 0, 0, false),
			},
			minX: 0, minY: 0, w: 1080, h: 1920,
		},
		{
			name: "zero-size output skipped",
			outs: []*wlOutput{
				mk(0, 0, 0, 0, 1, 0, 0, 0, 0, 0, false),
				mk(0, 0, 800, 600, 1, 0, 0, 0, 800, 600, true),
			},
			minX: 0, minY: 0, w: 800, h: 600,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			minX, minY, w, h, rects := desktopBounds(c.outs)
			if minX != c.minX || minY != c.minY || w != c.w || h != c.h {
				t.Fatalf("bounds = (%d,%d %dx%d), want (%d,%d %dx%d)", minX, minY, w, h, c.minX, c.minY, c.w, c.h)
			}
			if len(rects) == 0 {
				t.Fatal("no rectangles")
			}
		})
	}
}

func TestWlShmPix(t *testing.T) {
	for _, c := range []struct {
		format  uint32
		pixel   []byte
		r, g, b byte
	}{
		{0, []byte{10, 20, 30, 40}, 30, 20, 10},          // ARGB8888: B,G,R,A
		{1, []byte{10, 20, 30, 40}, 30, 20, 10},          // XRGB8888
		{0x34324258, []byte{10, 20, 30, 40}, 10, 20, 30}, // XBGR8888
		{0x34324241, []byte{10, 20, 30, 40}, 10, 20, 30}, // ABGR8888
	} {
		pix, err := wlShmPix(c.format)
		if err != nil {
			t.Fatalf("format 0x%x: %v", c.format, err)
		}
		r, g, b := pix(c.pixel)
		if r != c.r || g != c.g || b != c.b {
			t.Errorf("format 0x%x gave %d,%d,%d want %d,%d,%d", c.format, r, g, b, c.r, c.g, c.b)
		}
	}
	if _, err := wlShmPix(0xdeadbeef); err == nil {
		t.Error("unsupported format must fail")
	}
}

func decodeJPEG(t *testing.T, data []byte) image.Image {
	t.Helper()
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode JPEG: %v", err)
	}
	return img
}

func pixelAt(img image.Image, x, y int) (int, int, int) {
	r, g, b, _ := img.At(x, y).RGBA()
	return int(r >> 8), int(g >> 8), int(b >> 8)
}

func checkColor(t *testing.T, img image.Image, x, y int, dominant string) {
	t.Helper()
	r, g, b := pixelAt(img, x, y)
	switch dominant {
	case "red":
		if !(r > 160 && g < 90 && b < 90) {
			t.Errorf("pixel %d,%d = %d,%d,%d, want red", x, y, r, g, b)
		}
	case "green":
		if !(g > 160 && r < 90 && b < 90) {
			t.Errorf("pixel %d,%d = %d,%d,%d, want green", x, y, r, g, b)
		}
	case "blue":
		if !(b > 160 && r < 90 && g < 90) {
			t.Errorf("pixel %d,%d = %d,%d,%d, want blue", x, y, r, g, b)
		}
	case "white":
		if !(r > 190 && g > 190 && b > 190) {
			t.Errorf("pixel %d,%d = %d,%d,%d, want white", x, y, r, g, b)
		}
	}
}

func TestRawToJPEG(t *testing.T) {
	// 32x16 XRGB8888 (bytes B,G,R,X): top-left red, top-right green,
	// bottom-left blue, bottom-right white.
	w, h := 32, 16
	raw := make([]byte, w*h*4)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			off := (y*w + x) * 4
			switch {
			case x < 16 && y < 8:
				raw[off+2] = 255 // red
			case x >= 16 && y < 8:
				raw[off+1] = 255 // green
			case x < 16 && y >= 8:
				raw[off] = 255 // blue
			default:
				raw[off], raw[off+1], raw[off+2] = 255, 255, 255
			}
		}
	}
	pix := func(p []byte) (byte, byte, byte) { return p[2], p[1], p[0] }
	jpg, dw, dh, err := rawToJPEG(raw, w, h, w*4, 16, 95, false, pix)
	if err != nil {
		t.Fatal(err)
	}
	if dw != 16 || dh != 8 {
		t.Fatalf("size = %dx%d, want 16x8", dw, dh)
	}
	img := decodeJPEG(t, jpg)
	checkColor(t, img, 4, 2, "red")
	checkColor(t, img, 12, 2, "green")
	checkColor(t, img, 4, 6, "blue")
	checkColor(t, img, 12, 6, "white")

	// Flipping vertically puts the bottom row on top.
	jpg, _, _, err = rawToJPEG(raw, w, h, w*4, 16, 95, true, pix)
	if err != nil {
		t.Fatal(err)
	}
	img = decodeJPEG(t, jpg)
	checkColor(t, img, 4, 2, "blue")
	checkColor(t, img, 12, 2, "white")
	checkColor(t, img, 4, 6, "red")
	checkColor(t, img, 12, 6, "green")

	// Padded stride works.
	padded := make([]byte, w*4*h+16*h)
	for y := 0; y < h; y++ {
		copy(padded[y*(w*4+16):], raw[y*w*4:(y+1)*w*4])
	}
	if _, _, _, err := rawToJPEG(padded, w, h, w*4+16, 16, 80, false, pix); err != nil {
		t.Fatalf("padded stride: %v", err)
	}
	if _, _, _, err := rawToJPEG(raw[:10], w, h, w*4, 16, 80, false, pix); err == nil {
		t.Error("short frame must fail")
	}
	if _, _, _, err := rawToJPEG(raw, w, h, w*4-4, 16, 80, false, pix); err == nil {
		t.Error("bad stride must fail")
	}
	if _, _, _, err := rawToJPEG(raw, 0, h, 0, 16, 80, false, pix); err == nil {
		t.Error("zero width must fail")
	}
}

func TestPngToJPEG(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			if x < 32 {
				img.SetRGBA(x, y, color.RGBA{R: 255, G: 0, B: 0, A: 255})
			} else {
				img.SetRGBA(x, y, color.RGBA{R: 0, G: 0, B: 255, A: 255})
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	jpg, w, h, err := pngToJPEG(buf.Bytes(), 1280, 95)
	if err != nil {
		t.Fatal(err)
	}
	if w != 64 || h != 64 {
		t.Fatalf("size = %dx%d", w, h)
	}
	out := decodeJPEG(t, jpg)
	checkColor(t, out, 8, 32, "red")
	checkColor(t, out, 55, 32, "blue")

	jpg, w, h, err = pngToJPEG(buf.Bytes(), 16, 95)
	if err != nil {
		t.Fatal(err)
	}
	if w != 16 || h != 16 {
		t.Fatalf("scaled size = %dx%d, want 16x16", w, h)
	}
	out = decodeJPEG(t, jpg)
	checkColor(t, out, 2, 8, "red")
	checkColor(t, out, 13, 8, "blue")

	if _, _, _, err := pngToJPEG([]byte("not a png"), 1280, 80); err == nil {
		t.Error("bad PNG must fail")
	}
}

func TestKeys(t *testing.T) {
	for _, c := range []struct {
		r     rune
		code  uint32
		shift bool
		ok    bool
	}{
		{'a', 30, false, true},
		{'A', 30, true, true},
		{'q', 16, false, true},
		{'Q', 16, true, true},
		{'z', 44, false, true},
		{'m', 50, false, true},
		{'1', 2, false, true},
		{'!', 2, true, true},
		{'@', 3, true, true},
		{' ', 57, false, true},
		{'\n', 28, false, true},
		{'\t', 15, false, true},
		{'?', 53, true, true},
		{'_', 12, true, true},
		{'{', 26, true, true},
		{'|', 43, true, true},
		{'"', 40, true, true},
		{'>', 52, true, true},
		{':', 39, true, true},
		{'~', 41, true, true},
		{'+', 13, true, true},
		{'é', 0, false, false},
	} {
		k, ok := evdevForRune(c.r)
		if ok != c.ok || (ok && (k.code != c.code || k.shift != c.shift)) {
			t.Errorf("evdevForRune(%q) = %+v, %v; want code %d shift %v ok %v", c.r, k, ok, c.code, c.shift, c.ok)
		}
	}
	for _, c := range []struct {
		ks   uint32
		code uint32
		ok   bool
	}{
		{0xff0d, 28, true}, // Return
		{0xff08, 14, true}, // BackSpace
		{0xff52, 103, true},
		{0xff54, 108, true},
		{0xff51, 105, true},
		{0xff53, 106, true},
		{0xff55, 104, true},
		{0xff56, 109, true},
		{0xffbe, 59, true},
		{0xffc9, 88, true},
		{0xffe1, 42, true},
		{0xffe3, 29, true},
		{0xffe9, 56, true},
		{0xffeb, 125, true},
		{0xffff, 111, true},
		{'x', 45, true},
		{'X', 45, true},
		{0x1234, 0, false},
	} {
		k, ok := evdevForKeysym(c.ks)
		if ok != c.ok || (ok && k.code != c.code) {
			t.Errorf("evdevForKeysym(0x%x) = %+v, %v", c.ks, k, ok)
		}
	}
	if k, err := keyNameEvdev(" Enter "); err != nil || k.code != 28 {
		t.Fatalf("keyNameEvdev Enter = %+v, %v", k, err)
	}
	if k, err := keyNameEvdev("PAGEDOWN"); err != nil || k.code != 109 {
		t.Fatalf("keyNameEvdev PAGEDOWN = %+v, %v", k, err)
	}
	if _, err := keyNameEvdev("nosuchkey"); err == nil {
		t.Error("unknown key name must fail")
	}
	if !strings.HasPrefix(string(keymapXKB), "xkb_keymap") || len(keymapXKB) < 1000 {
		t.Fatalf("embedded keymap looks wrong (%d bytes)", len(keymapXKB))
	}
	for _, want := range []string{"<AD01>", "<LFSH>", "xkb_symbols"} {
		if !strings.Contains(string(keymapXKB), want) {
			t.Errorf("embedded keymap lacks %q", want)
		}
	}
}

func TestPortalFile(t *testing.T) {
	good := []struct{ uri, want string }{
		{"file:///tmp/shot.png", "/tmp/shot.png"},
		{"file://localhost/tmp/a%20b.png", "/tmp/a b.png"},
		{"file:///run/user/1000/Pictures/shot.png", "/run/user/1000/Pictures/shot.png"},
	}
	for _, c := range good {
		got, err := portalFile(c.uri)
		if err != nil || got != c.want {
			t.Errorf("portalFile(%q) = %q, %v; want %q", c.uri, got, err, c.want)
		}
	}
	bad := []string{
		"",
		"http://example.com/shot.png",
		"file://otherhost/tmp/shot.png",
		"file:///",
		"file:relative.png",
		"file://relative/path.png",
		"://bad",
	}
	for _, uri := range bad {
		if got, err := portalFile(uri); err == nil {
			t.Errorf("portalFile(%q) = %q, want error", uri, got)
		}
	}
}

func TestDBusASVRoundtrip(t *testing.T) {
	w := dbusWriter{}
	w.b = append(w.b, 7) // misalign the stream before the uint32
	w.u32(42)
	vals := map[string]any{
		"flag":  true,
		"name":  "hello world",
		"count": uint32(7),
		"neg":   int32(-3),
		"ratio": 1.25,
		"sig":   "a{sv}",
	}
	writeASV(&w, vals)
	r := dbusReader{b: w.b}
	if r.b[r.pos] != 7 {
		t.Fatalf("leading byte = %d", r.b[r.pos])
	}
	r.pos++
	if v, err := r.u32(); err != nil || v != 42 {
		t.Fatalf("aligned uint: %v %v", v, err)
	}
	got, err := r.asv()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(vals) {
		t.Fatalf("got %d values, want %d: %#v", len(got), len(vals), got)
	}
	for k, want := range vals {
		if got[k] != want {
			t.Errorf("key %q = %#v, want %#v", k, got[k], want)
		}
	}
}

func TestPortalScreenshot(t *testing.T) {
	for _, signalFirst := range []bool{false, true} {
		name := "reply first"
		if signalFirst {
			name = "signal first"
		}
		t.Run(name, func(t *testing.T) {
			srv := startFakePortal(t, signalFirst)
			d, err := dialDBus(srv.busPath)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			if err := d.dbusHello(); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				jpg, w, h, err := portalScreenshot(d, 1280, 95)
				if err != nil {
					t.Fatalf("screenshot %d: %v", i, err)
				}
				if w != 64 || h != 32 {
					t.Fatalf("size = %dx%d", w, h)
				}
				img := decodeJPEG(t, jpg)
				checkColor(t, img, 8, 16, "red")
				checkColor(t, img, 55, 16, "blue")
			}
			if err := srv.serverErr(); err != nil {
				t.Fatal(err)
			}
			srv.mu.Lock()
			files := append([]string(nil), srv.files...)
			inter := append([]bool(nil), srv.interactive...)
			if !srv.helloSeen || len(srv.matches) == 0 || !strings.Contains(srv.matches[0], "Response") {
				t.Errorf("bus setup missing: hello=%v matches=%v", srv.helloSeen, srv.matches)
			}
			srv.mu.Unlock()
			if len(files) != 2 {
				t.Fatalf("portal made %d screenshots, want 2", len(files))
			}
			for i, f := range files {
				if inter[i] {
					t.Errorf("screenshot %d asked for interactive mode", i)
				}
				if _, err := os.Stat(f); !os.IsNotExist(err) {
					t.Errorf("portal PNG %s was not deleted (err %v)", f, err)
				}
			}
		})
	}
}

func TestDBusPortalMissing(t *testing.T) {
	// A bus that does not own the portal name is reported, not treated as KDE.
	dir := t.TempDir()
	bus := filepath.Join(dir, "bus")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: bus, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		uc, err := ln.AcceptUnix()
		if err != nil {
			return
		}
		defer uc.Close()
		br := bufio.NewReader(uc)
		readLine := func() string {
			s, _ := br.ReadString('\n')
			return strings.TrimRight(s, "\r\n")
		}
		readLine()
		uc.Write([]byte("OK 1\r\n"))
		readLine()
		uc.Write([]byte("AGREE_UNIX_FD\r\n"))
		readLine()
		d := &dbusConn{uc: uc, r: br}
		for {
			m, err := d.readMessage(5 * time.Second)
			if err != nil {
				return
			}
			var rep []byte
			switch m.member {
			case "Hello":
				rep = testDBusMsg(2, 1, m.serial, "", "", "", "s", func(w *dbusWriter) { w.str(":1.5") })
			case "NameHasOwner":
				rep = testDBusMsg(2, 2, m.serial, "", "", "", "b", func(w *dbusWriter) { w.u32(0) })
			default:
				return
			}
			uc.Write(rep)
		}
	}()
	d, err := dialDBus(bus)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.dbusHello(); err != nil {
		t.Fatal(err)
	}
	owner, err := d.dbusNameHasOwner("org.freedesktop.portal.Desktop")
	if err != nil || owner {
		t.Fatalf("NameHasOwner = %v, %v; want false", owner, err)
	}
}

type stubWaylandBackend struct {
	w, h    int
	jpg     []byte
	capture error
	got     []string
}

func (s *stubWaylandBackend) Size() (int, int) { return s.w, s.h }
func (s *stubWaylandBackend) Capture(maxW, quality int) ([]byte, int, int, error) {
	if s.capture != nil {
		return nil, 0, 0, s.capture
	}
	return s.jpg, s.w, s.h, nil
}
func (s *stubWaylandBackend) Move(x, y int) error { s.got = append(s.got, "move"); return nil }
func (s *stubWaylandBackend) Click(x, y int, button string) error {
	s.got = append(s.got, "click:"+button)
	return nil
}
func (s *stubWaylandBackend) Wheel(x, y, amount int) error {
	s.got = append(s.got, "wheel")
	return nil
}
func (s *stubWaylandBackend) Key(name string) error { s.got = append(s.got, "key:"+name); return nil }
func (s *stubWaylandBackend) Text(text string) error {
	s.got = append(s.got, "text:"+text)
	return nil
}
func (s *stubWaylandBackend) Close() {}

func TestHandleWaylandRequest(t *testing.T) {
	frames := t.TempDir()
	jpg := []byte{0xff, 0xd8, 1, 2, 3, 0xff, 0xd9}
	stub := &stubWaylandBackend{w: 640, h: 480, jpg: jpg}
	ev := handleWaylandRequest(stub, waylandRequest{ID: 3, Op: "shot", MaxW: 1000, Quality: 70}, frames)
	if ev.Event != "shot" || !ev.OK || ev.ID != 3 || ev.W != 640 || ev.H != 480 {
		t.Fatalf("shot event = %+v", ev)
	}
	got, err := os.ReadFile(filepath.Join(frames, "current.jpg"))
	if err != nil || !bytes.Equal(got, jpg) {
		t.Fatalf("frame file = %v, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(frames, "current.jpg.tmp")); !os.IsNotExist(err) {
		t.Errorf("temporary frame file was left behind")
	}
	for _, req := range []waylandRequest{
		{ID: 4, Op: "move", X: 1, Y: 2},
		{ID: 5, Op: "click", X: 1, Y: 2, Button: "right"},
		{ID: 6, Op: "wheel", Amount: -2},
		{ID: 7, Op: "key", Key: "Enter"},
		{ID: 8, Op: "text", Text: "hi"},
	} {
		ev := handleWaylandRequest(stub, req, frames)
		if ev.Event != "done" || !ev.OK || ev.ID != req.ID {
			t.Errorf("%s event = %+v", req.Op, ev)
		}
	}
	if !strings.Contains(strings.Join(stub.got, ","), "click:right") || stub.got[4] != "text:hi" {
		t.Errorf("input calls = %v", stub.got)
	}
	stub.capture = os.ErrPermission
	ev = handleWaylandRequest(stub, waylandRequest{ID: 9, Op: "shot"}, frames)
	if ev.OK || ev.Event != "done" || !strings.Contains(ev.Msg, "permission") {
		t.Fatalf("capture error event = %+v", ev)
	}
	ev = handleWaylandRequest(stub, waylandRequest{ID: 10, Op: "bogus"}, frames)
	if ev.OK || !strings.Contains(ev.Msg, "bogus") {
		t.Fatalf("unknown op event = %+v", ev)
	}
}

// The parent-side plumbing test uses a small shell stand-in for the Wayland
// child, like the GNOME helper test does.
const fakeWaylandHelper = `#!/bin/sh
frames="$2"
mkdir -p "$frames"
printf '\377\330\377\300\000\021\010\000\310\000\240\003\001\021\000\002\021\001\003\021\001\377\331' > "$frames/current.jpg"
log="$frames/../wayland-input.log"
echo '{"event":"ready","w":320,"h":200,"capture":"fake","input":true}'
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$log"
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"op":"shot"'*)
      echo "{\"event\":\"shot\",\"id\":$id,\"ok\":true,\"w\":320,\"h\":200}" ;;
    *'"op":"key"'*'"key":"bad"'*)
      echo "{\"event\":\"done\",\"id\":$id,\"ok\":false,\"msg\":\"unknown key\"}" ;;
    *)
      echo "{\"event\":\"done\",\"id\":$id,\"ok\":true}" ;;
  esac
done
`

func TestWaylandParentPlumbing(t *testing.T) {
	oldUID, oldRoot, oldExe, oldConn, oldRetry, oldErr, oldNote, oldShot :=
		waylandDropUID, waylandRunRoot, waylandExe, wconn, waylandRetry, waylandErrMsg, waylandLastNote, waylandShotErr
	defer func() {
		waylandDropUID, waylandRunRoot, waylandExe, wconn, waylandRetry, waylandErrMsg, waylandLastNote, waylandShotErr =
			oldUID, oldRoot, oldExe, oldConn, oldRetry, oldErr, oldNote, oldShot
	}()
	tmp := t.TempDir()
	root := filepath.Join(tmp, "run", "user")
	userDir := filepath.Join(root, "1000")
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(userDir, "bus"), nil, 0o600)
	script := filepath.Join(tmp, "fake-wayland-helper")
	if err := os.WriteFile(script, []byte(fakeWaylandHelper), 0o755); err != nil {
		t.Fatal(err)
	}
	waylandDropUID, waylandRunRoot, waylandExe = false, root, script
	wconn, waylandRetry, waylandErrMsg, waylandLastNote, waylandShotErr = nil, time.Time{}, "", "", ""

	ensureWayland()
	deadline := time.Now().Add(5 * time.Second)
	for !waylandReady() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !waylandReady() {
		t.Fatalf("helper never became ready: %s", waylandErrText())
	}
	if w, h := waylandSize(); w != 320 || h != 200 {
		t.Fatalf("size = %dx%d", w, h)
	}
	jpg, err := waylandFrame(1280, 55)
	if err != nil {
		t.Fatal(err)
	}
	if len(jpg) < 4 || jpg[len(jpg)-2] != 0xff || jpg[len(jpg)-1] != 0xd9 {
		t.Fatalf("frame is not a complete JPEG: %v", jpg)
	}
	if err := waylandInput(command{Type: "click", X: 5, Y: 6, Button: "left"}); err != nil {
		t.Fatalf("click: %v", err)
	}
	if err := waylandInput(command{Type: "key", Key: "bad"}); err == nil || !strings.Contains(err.Error(), "unknown key") {
		t.Fatalf("bad key error = %v", err)
	}
	w := wconn
	w.mu.Lock()
	cmd := w.cmd
	w.mu.Unlock()
	if err := w.in.Close(); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		w.mu.Lock()
		done := w.cmd == nil
		w.mu.Unlock()
		if done {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if waylandReady() {
		t.Error("helper should not be ready after it stopped")
	}
	if _, err := waylandFrame(1280, 55); err == nil {
		t.Error("frame after helper stopped must fail")
	}
	_ = cmd
	var logText string
	for i := 0; i < 100; i++ {
		b, _ := os.ReadFile(filepath.Join(userDir, "wayland-input.log"))
		if logText = string(b); strings.Contains(logText, `"op":"click"`) && strings.Contains(logText, `"key":"bad"`) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, want := range []string{`"op":"shot"`, `"op":"click"`, `"x":5`, `"y":6`, `"button":"left"`, `"key":"bad"`} {
		if !strings.Contains(logText, want) {
			t.Errorf("helper never received %s\n%s", want, logText)
		}
	}
	wconn = nil
}

func TestReadWaylandFrameRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.jpg")
	if err := os.WriteFile(target, []byte{0xff, 0xd8, 1, 2, 0xff, 0xd9}, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "current.jpg")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks not available: %v", err)
	}
	if _, err := readWaylandFrame(link); err == nil {
		t.Fatal("a symlinked frame file must be refused")
	}
	if b, err := readWaylandFrame(target); err != nil || len(b) != 6 {
		t.Fatalf("regular frame = %v, %v", b, err)
	}
}

func TestWaylandSessionDetection(t *testing.T) {
	oldRoot := waylandRunRoot
	defer func() { waylandRunRoot = oldRoot }()
	root := t.TempDir()
	dir := filepath.Join(root, "1000")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "bus"), nil, 0o600)
	waylandRunRoot = root
	if waylandSession() {
		t.Fatal("no Wayland socket yet")
	}
	sock := filepath.Join(dir, "wayland-0")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan struct{})
	go func() {
		c, err := ln.AcceptUnix()
		if err == nil {
			close(accepted)
			c.Close()
		}
	}()
	if !waylandSession() {
		t.Fatal("live Wayland socket was not detected")
	}
	select {
	case <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("Wayland socket check did not connect")
	}
	ln.Close()
	// The stale socket file is still there, but nothing listens on it.
	if waylandSession() {
		t.Fatal("stale Wayland socket file must not mark a Wayland session")
	}
	os.Remove(sock)
}

func TestWaylandSocketCandidates(t *testing.T) {
	t.Setenv("WAYLAND_DISPLAY", "wayland-9")
	dir := t.TempDir()
	got := waylandSocketCandidates(dir)
	if len(got) < 2 || got[0] != filepath.Join(dir, "wayland-9") || got[1] != filepath.Join(dir, "wayland-0") {
		t.Fatalf("candidates = %v", got)
	}
	t.Setenv("WAYLAND_DISPLAY", "/tmp/abs-wayland")
	got = waylandSocketCandidates(dir)
	if len(got) == 0 || got[0] != "/tmp/abs-wayland" {
		t.Fatalf("absolute WAYLAND_DISPLAY candidate missing: %v", got)
	}
}
