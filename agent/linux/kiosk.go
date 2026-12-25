package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// GNOME Kiosk is a small compositor that runs one full-screen program. The
// installer of openSUSE Leap 16 (Agama) shows its browser in it, as root, and
// has neither PyGObject nor the GStreamer parts gnome_helper.py needs. Agama
// starts it with --unsafe-mode, which lets programs on the session bus ask the
// compositor for a screenshot, the way its own agama-screenshot does. Normal
// GNOME Shell refuses the same call, and the caller then tries other tools.
// Input goes through /dev/uinput, as for KDE Plasma 6 (see uinput.go).

const (
	kioskTool    = "gnome-kiosk"
	shellShot    = "org.gnome.Shell.Screenshot"
	shellShotObj = "/org/gnome/Shell/Screenshot"
)

// kioskBus returns a session bus connection on which the screenshot service
// is present.
func (r *wlRuntime) kioskBus() (*dbusConn, error) {
	if r.shellBus != nil && !r.shellBus.isDead() {
		return r.shellBus, nil
	}
	r.closeKioskBus()
	path := dbusSocketPath(r.runtime)
	if path == "" {
		return nil, fmt.Errorf("no session bus")
	}
	d, err := dialDBus(path)
	if err != nil {
		return nil, err
	}
	if err := d.dbusHello(); err != nil {
		d.Close()
		return nil, err
	}
	owner, err := d.dbusNameHasOwner(shellShot)
	if err == nil && !owner {
		err = fmt.Errorf("the screenshot service is not running")
	}
	if err != nil {
		d.Close()
		return nil, err
	}
	r.shellBus = d
	return d, nil
}

func (r *wlRuntime) closeKioskBus() {
	if r.shellBus != nil {
		r.shellBus.Close()
		r.shellBus = nil
	}
}

func (r *wlRuntime) kioskScreenshot(maxW, quality int) ([]byte, int, int, error) {
	fail := func(err error) ([]byte, int, int, error) {
		r.closeKioskBus() // start with a fresh connection next time
		return nil, 0, 0, err
	}
	d, err := r.kioskBus()
	if err != nil {
		return fail(err)
	}
	dir := r.runtime
	if dir == "" {
		dir = os.TempDir()
	}
	// The compositor refuses to overwrite a file, so every picture gets a new name.
	out := filepath.Join(dir, fmt.Sprintf("bootbeam-kiosk-%d.png", time.Now().UnixNano()))
	defer os.Remove(out)
	rep, err := d.dbusCall(shellShot, shellShotObj, shellShot, "Screenshot", "bbs", func(w *dbusWriter) {
		w.u32(1) // include the mouse pointer
		w.u32(0) // no flash
		w.str(out)
	}, nil)
	if err != nil {
		return fail(err)
	}
	body := dbusReader{b: rep.body}
	if ok, err := body.u32(); err != nil || ok == 0 {
		return fail(fmt.Errorf("the compositor took no picture"))
	}
	png, err := os.ReadFile(out)
	if err != nil || len(png) == 0 {
		return fail(fmt.Errorf("the compositor saved no picture"))
	}
	return pngToJPEG(png, maxW, quality)
}
