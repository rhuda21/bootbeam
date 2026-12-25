package main

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestShotBackendGnomeKiosk(t *testing.T) {
	bus := startFakePortal(t, false)
	bus.kiosk = true
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+bus.busPath)
	t.Setenv("PATH", t.TempDir())
	r := &wlRuntime{runtime: bus.dir}
	b, capture, err := newShotBackend(r)
	if err != nil {
		t.Fatal(err)
	}
	if capture != "screenshot-gnome-kiosk" || b.hasInput() {
		t.Fatalf("capture %q, input %v; want the kiosk picture and uinput", capture, b.hasInput())
	}
	bus.mu.Lock()
	bus.dropShots = 1
	bus.mu.Unlock()
	b.Capture(1280, 95) // the bus drops this one
	jpg, w, h, err := b.Capture(1280, 95)
	if err != nil || w != 64 || h != 32 || len(jpg) < 100 {
		t.Fatalf("after a dropped connection: %v %dx%d %d bytes", err, w, h, len(jpg))
	}
	if left, _ := filepath.Glob(filepath.Join(bus.dir, "bootbeam-kiosk-*")); len(left) != 0 {
		t.Errorf("pictures left behind: %v", left)
	}
	r.closeKioskBus()
	if err := bus.serverErr(); err != nil {
		t.Fatal(err)
	}
}

// Agama's kiosk runs as root. A root login without a desktop must not count,
// and a normal desktop user always comes first.
func TestGnomeUserRootKiosk(t *testing.T) {
	root := t.TempDir()
	add := func(n string) {
		os.MkdirAll(filepath.Join(root, n), 0o755)
		os.WriteFile(filepath.Join(root, n, "bus"), nil, 0o600)
	}
	add("0")
	if _, _, ok := gnomeUser(root); ok {
		t.Fatal("root without a desktop was picked")
	}
	ln, err := net.Listen("unix", filepath.Join(root, "0", "wayland-0"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	add("474")
	if uid, dir, ok := gnomeUser(root); !ok || uid != 0 || dir != filepath.Join(root, "0") {
		t.Fatalf("got %d %q %v; want root's kiosk", uid, dir, ok)
	}
	add("1000")
	if uid, _, _ := gnomeUser(root); uid != 1000 {
		t.Fatalf("got %d, want the normal user", uid)
	}
}
