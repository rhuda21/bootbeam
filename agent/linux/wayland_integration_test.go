package main

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func setupWaylandEnv(t *testing.T, dir, waylandDisplay string) {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("WAYLAND_DISPLAY", waylandDisplay)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
}

func reqArgs(r fakeWlReq) *wlArgs { return &wlArgs{b: append([]byte(nil), r.args...)} }

func fixedInt(v float64) int32 { return int32(math.Round(v * 256)) }

func TestWaylandWlrootsBackend(t *testing.T) {
	srv := startFakeWl(t, fakeWlCaps{
		shm: true, seat: true, xdg: true, screencopy: true, vptr: true, vkey: true,
		outputs: []fakeWlOutputSpec{
			fakeOutput(0, 0, 40, 20),
			fakeOutput(40, 0, 40, 20),
		},
	})
	setupWaylandEnv(t, srv.dir, filepath.Base(srv.path))

	r, err := openWaylandRuntime()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if len(r.outputs) != 2 {
		t.Fatalf("outputs = %d, want 2", len(r.outputs))
	}
	minX, minY, w, h, rects := desktopBounds(r.outputs)
	if minX != 0 || minY != 0 || w != 80 || h != 20 || len(rects) != 2 {
		t.Fatalf("desktop bounds = %d,%d %dx%d (%d rects)", minX, minY, w, h, len(rects))
	}
	if rects[1].x != 40 || rects[1].w != 40 {
		t.Fatalf("second output rect = %+v", rects[1])
	}

	backend, capture, err := r.openBackend()
	if err != nil {
		t.Fatal(err)
	}
	if capture != "wlr-screencopy" {
		t.Fatalf("capture kind = %q", capture)
	}
	if bw, bh := backend.Size(); bw != 80 || bh != 20 {
		t.Fatalf("backend size = %dx%d", bw, bh)
	}

	jpg, cw, ch, err := backend.Capture(80, 95)
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	if cw != 80 || ch != 20 {
		t.Fatalf("capture size = %dx%d, want 80x20", cw, ch)
	}
	img := decodeJPEG(t, jpg)
	// Each output is red on its left half and blue on its right half.
	checkColor(t, img, 5, 10, "red")
	checkColor(t, img, 35, 10, "blue")
	checkColor(t, img, 45, 10, "red")
	checkColor(t, img, 75, 10, "blue")

	sizes, starts := srv.keymapInfo()
	if len(sizes) != 1 || sizes[0] != len(keymapXKB) || !starts[0] {
		t.Fatalf("keymap sent = sizes %v starts %v", sizes, starts)
	}

	if err := backend.Move(5, 6); err != nil {
		t.Fatal(err)
	}
	if err := r.conn.roundtrip(); err != nil {
		t.Fatal(err)
	}
	moves := srv.requests("zwlr_virtual_pointer_v1", 1)
	if len(moves) != 1 {
		t.Fatalf("motion_absolute requests = %d", len(moves))
	}
	a := reqArgs(moves[0])
	_ = a.Uint() // time
	mx, my, extW, extH := a.Uint(), a.Uint(), a.Uint(), a.Uint()
	if mx != 5 || my != 6 || extW != 80 || extH != 20 {
		t.Fatalf("motion_absolute = %d,%d extent %d,%d", mx, my, extW, extH)
	}

	if err := backend.Click(10, 12, "right"); err != nil {
		t.Fatal(err)
	}
	if err := r.conn.roundtrip(); err != nil {
		t.Fatal(err)
	}
	var buttons [][2]uint32
	for _, req := range srv.requests("zwlr_virtual_pointer_v1", 2) {
		ba := reqArgs(req)
		_ = ba.Uint()
		buttons = append(buttons, [2]uint32{ba.Uint(), ba.Uint()})
	}
	if len(buttons) != 2 || buttons[0][0] != 0x111 || buttons[0][1] != 1 || buttons[1][0] != 0x111 || buttons[1][1] != 0 {
		t.Fatalf("button requests = %v", buttons)
	}

	if err := backend.Wheel(20, 10, 2); err != nil {
		t.Fatal(err)
	}
	if err := r.conn.roundtrip(); err != nil {
		t.Fatal(err)
	}
	discrete := srv.requests("zwlr_virtual_pointer_v1", 7)
	if len(discrete) != 1 {
		t.Fatalf("axis_discrete requests = %d", len(discrete))
	}
	da := reqArgs(discrete[0])
	_ = da.Uint()
	axis, val, steps := da.Uint(), da.Fixed(), da.Int()
	if axis != 0 || fixedInt(val) != -30*256 || steps != -2 {
		t.Fatalf("axis_discrete = axis %d value %v steps %d", axis, val, steps)
	}
	if len(srv.requests("zwlr_virtual_pointer_v1", 5)) != 1 {
		t.Error("axis_source was not sent")
	}
	if got := len(srv.requests("zwlr_virtual_pointer_v1", 4)); got < 6 {
		t.Errorf("pointer frame requests = %d, want at least 6", got)
	}

	if err := backend.Key("Enter"); err != nil {
		t.Fatal(err)
	}
	if err := backend.Text("A!"); err != nil {
		t.Fatal(err)
	}
	if err := r.conn.roundtrip(); err != nil {
		t.Fatal(err)
	}
	type keyEvent struct{ code, state uint32 }
	var keys []keyEvent
	for _, req := range srv.requests("zwp_virtual_keyboard_v1", 1) {
		ka := reqArgs(req)
		_ = ka.Uint()
		keys = append(keys, keyEvent{ka.Uint(), ka.Uint()})
	}
	want := []keyEvent{
		{28, 1}, {28, 0},
		{42, 1}, {30, 1}, {30, 0}, {42, 0},
		{42, 1}, {2, 1}, {2, 0}, {42, 0},
	}
	if len(keys) != len(want) {
		t.Fatalf("key events = %v, want %v", keys, want)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Fatalf("key event %d = %v, want %v", i, keys[i], want[i])
		}
	}

	if err := srv.serverErr(); err != nil {
		t.Fatal(err)
	}
	backend.Close()
}

func TestWaylandKDEPortalBackend(t *testing.T) {
	srv := startFakeWl(t, fakeWlCaps{
		seat: true, xdg: true, fakeInput: true,
		outputs: []fakeWlOutputSpec{fakeOutput(0, 0, 64, 32)},
	})
	portal := startFakePortal(t, false)
	setupWaylandEnv(t, srv.dir, filepath.Base(srv.path))
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+portal.busPath)

	r, err := openWaylandRuntime()
	if err != nil {
		t.Fatal(err)
	}
	backend, capture, err := r.openBackend()
	if err != nil {
		r.Close()
		t.Fatal(err)
	}
	if capture != "kde-portal" {
		t.Fatalf("capture kind = %q", capture)
	}

	jpg, cw, ch, err := backend.Capture(1280, 95)
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	if cw != 64 || ch != 32 {
		t.Fatalf("capture size = %dx%d, want 64x32", cw, ch)
	}
	img := decodeJPEG(t, jpg)
	checkColor(t, img, 8, 16, "red")
	checkColor(t, img, 55, 16, "blue")
	if err := portal.serverErr(); err != nil {
		t.Fatal(err)
	}
	portal.mu.Lock()
	if portal.shotCount != 1 || len(portal.interactive) != 1 || portal.interactive[0] {
		t.Errorf("portal calls = count %d interactive %v", portal.shotCount, portal.interactive)
	}
	for _, f := range portal.files {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Errorf("portal PNG %s was not deleted", f)
		}
	}
	portal.mu.Unlock()

	// KDE fake input requests: verify coordinates, buttons, wheel and keys.
	if err := backend.Move(5, 6); err != nil {
		t.Fatal(err)
	}
	if err := r.conn.roundtrip(); err != nil {
		t.Fatal(err)
	}
	moves := srv.requests("org_kde_kwin_fake_input", 9)
	if len(moves) != 1 {
		t.Fatalf("pointer_motion_absolute requests = %d", len(moves))
	}
	a := reqArgs(moves[0])
	if x, y := a.Fixed(), a.Fixed(); fixedInt(x) != 5*256 || fixedInt(y) != 6*256 {
		t.Fatalf("pointer_motion_absolute = %v,%v", x, y)
	}

	if err := backend.Click(10, 12, "middle"); err != nil {
		t.Fatal(err)
	}
	if err := r.conn.roundtrip(); err != nil {
		t.Fatal(err)
	}
	var buttons [][2]uint32
	for _, req := range srv.requests("org_kde_kwin_fake_input", 2) {
		ba := reqArgs(req)
		buttons = append(buttons, [2]uint32{ba.Uint(), ba.Uint()})
	}
	if len(buttons) != 2 || buttons[0][0] != 0x112 || buttons[0][1] != 1 || buttons[1][0] != 0x112 || buttons[1][1] != 0 {
		t.Fatalf("button requests = %v", buttons)
	}

	if err := backend.Wheel(20, 10, 2); err != nil {
		t.Fatal(err)
	}
	if err := r.conn.roundtrip(); err != nil {
		t.Fatal(err)
	}
	axes := srv.requests("org_kde_kwin_fake_input", 3)
	if len(axes) != 1 {
		t.Fatalf("axis requests = %d", len(axes))
	}
	aa := reqArgs(axes[0])
	if axis, val := aa.Uint(), aa.Fixed(); axis != 0 || fixedInt(val) != -30*256 {
		t.Fatalf("axis = %d, %v", axis, val)
	}

	if err := backend.Key("Enter"); err != nil {
		t.Fatal(err)
	}
	if err := backend.Text("A!"); err != nil {
		t.Fatal(err)
	}
	if err := r.conn.roundtrip(); err != nil {
		t.Fatal(err)
	}
	type keyEvent struct{ code, state uint32 }
	want := []keyEvent{
		{28, 1}, {28, 0},
		{42, 1}, {30, 1}, {30, 0}, {42, 0},
		{42, 1}, {2, 1}, {2, 0}, {42, 0},
	}
	var keys []keyEvent
	for _, req := range srv.requests("org_kde_kwin_fake_input", 10) {
		ka := reqArgs(req)
		keys = append(keys, keyEvent{ka.Uint(), ka.Uint()})
	}
	if len(keys) != len(want) {
		t.Fatalf("key events = %v, want %v", keys, want)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Fatalf("key event %d = %v, want %v", i, keys[i], want[i])
		}
	}
	if len(srv.requests("org_kde_kwin_fake_input", 0)) != 1 {
		t.Error("authenticate was not sent")
	}

	if err := srv.serverErr(); err != nil {
		t.Fatal(err)
	}
	backend.Close()
}

func TestWaylandKDEBackendReconnectsPortal(t *testing.T) {
	srv := startFakeWl(t, fakeWlCaps{
		seat: true, xdg: true, fakeInput: true,
		outputs: []fakeWlOutputSpec{fakeOutput(0, 0, 64, 32)},
	})
	portal := startFakePortal(t, false)
	setupWaylandEnv(t, srv.dir, filepath.Base(srv.path))
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+portal.busPath)

	r, err := openWaylandRuntime()
	if err != nil {
		t.Fatal(err)
	}
	backend, _, err := r.openBackend()
	if err != nil {
		r.Close()
		t.Fatal(err)
	}
	portal.mu.Lock()
	portal.dropShots = 1
	portal.mu.Unlock()

	// The first screenshot kills the bus connection; Capture must reconnect
	// and try once more.
	jpg, w, h, err := backend.Capture(1280, 95)
	if err != nil {
		t.Fatalf("capture after bus drop: %v", err)
	}
	if w != 64 || h != 32 {
		t.Fatalf("size = %dx%d", w, h)
	}
	img := decodeJPEG(t, jpg)
	checkColor(t, img, 8, 16, "red")
	checkColor(t, img, 55, 16, "blue")
	if _, _, _, err := backend.Capture(1280, 95); err != nil {
		t.Fatalf("second capture: %v", err)
	}
	if err := portal.serverErr(); err != nil {
		t.Fatal(err)
	}
	portal.mu.Lock()
	if portal.shotCount != 2 {
		t.Errorf("portal screenshots = %d, want 2", portal.shotCount)
	}
	portal.mu.Unlock()
	backend.Close()
}

func TestWaylandUnsupportedCompositor(t *testing.T) {
	srv := startFakeWl(t, fakeWlCaps{
		shm: true, seat: true, xdg: true,
		outputs: []fakeWlOutputSpec{fakeOutput(0, 0, 80, 60)},
	})
	setupWaylandEnv(t, srv.dir, filepath.Base(srv.path))
	r, err := openWaylandRuntime()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, _, err := r.openBackend(); err == nil {
		t.Fatal("compositor without capture protocols must not open a backend")
	}
	if err := srv.serverErr(); err != nil {
		t.Fatal(err)
	}
}

func TestWaylandNoSocket(t *testing.T) {
	dir := t.TempDir()
	setupWaylandEnv(t, dir, "")
	if _, err := openWaylandRuntime(); err == nil {
		t.Fatal("openWaylandRuntime without a compositor must fail")
	}
}

func TestCompositeWayland(t *testing.T) {
	solid := func(w, h int, r, g, b byte, yInv bool) *rawCapture {
		raw := make([]byte, w*h*4)
		for i := 0; i < w*h; i++ {
			raw[i*4+0] = b
			raw[i*4+1] = g
			raw[i*4+2] = r
			raw[i*4+3] = 255
		}
		return &rawCapture{raw: raw, w: w, h: h, stride: w * 4, format: 1, yInv: yInv}
	}
	// Two 32x16 outputs side by side, scaled down to maxW 32: the first is
	// red and the second blue.
	outs := []capturedOutput{
		{rect: outputRect{x: 0, y: 0, w: 32, h: 16}, cap: solid(32, 16, 255, 0, 0, false)},
		{rect: outputRect{x: 32, y: 0, w: 32, h: 16}, cap: solid(32, 16, 0, 0, 255, false)},
	}
	jpg, w, h, err := compositeWayland(outs, 0, 0, 64, 16, 32, 95)
	if err != nil {
		t.Fatal(err)
	}
	if w != 32 || h != 8 {
		t.Fatalf("size = %dx%d, want 32x8", w, h)
	}
	img := decodeJPEG(t, jpg)
	checkColor(t, img, 6, 4, "red")
	checkColor(t, img, 26, 4, "blue")

	// A negative origin and a vertically flipped capture still land correctly.
	flippedOuts := []capturedOutput{
		{rect: outputRect{x: -16, y: -8, w: 16, h: 8}, cap: solid(16, 8, 0, 255, 0, true)},
	}
	jpg, w, h, err = compositeWayland(flippedOuts, -16, -8, 16, 8, 16, 95)
	if err != nil {
		t.Fatal(err)
	}
	if w != 16 || h != 8 {
		t.Fatalf("flipped size = %dx%d", w, h)
	}
	checkColor(t, decodeJPEG(t, jpg), 8, 4, "green")

	if _, _, _, err := compositeWayland(nil, 0, 0, 0, 0, 1280, 80); err == nil {
		t.Error("empty desktop must fail")
	}
	bad := []capturedOutput{{rect: outputRect{id: 1, x: 0, y: 0, w: 4, h: 4}, cap: &rawCapture{raw: make([]byte, 64), w: 4, h: 4, stride: 16, format: 0xdeadbeef}}}
	if _, _, _, err := compositeWayland(bad, 0, 0, 4, 4, 1280, 80); err == nil {
		t.Error("unsupported pixel format must fail")
	}
}
