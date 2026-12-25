package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// shotBackend is the last Wayland path for compositors that offer neither
// wlr-screencopy nor KDE's fake-input protocol (Plasma 6 does not advertise
// the latter to ordinary programs). The picture comes from the desktop's own
// screenshot tool, run as the desktop user: Spectacle on KDE, or the desktop
// portal's Screenshot interface. Input is not handled here: it has no
// Wayland interface a program may use, so the root helper (see uinput.go)
// types and clicks through a virtual keyboard and mouse instead.
type shotBackend struct {
	r         *wlRuntime
	tool      string // "spectacle", "grim", "gnome-screenshot", "gnome-kiosk" or "portal"
	spectacle string
}

var shotTools = []struct {
	name string
	args func(out string) []string
}{
	{"spectacle", func(out string) []string { return []string{"-b", "-n", "-f", "-o", out} }},
	{"grim", func(out string) []string { return []string{out} }},
	{"gnome-screenshot", func(out string) []string { return []string{"-f", out} }},
}

func newShotBackend(r *wlRuntime) (*shotBackend, string, error) {
	b := &shotBackend{r: r}
	// Prove that a tool really produces a picture now, so the dashboard shows
	// a precise error instead of a helper that never gets a frame.
	var errs []string
	if _, _, _, err := b.Capture(320, 40); err != nil {
		errs = append(errs, err.Error())
		return nil, "", fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return b, "screenshot-" + b.tool, nil
}

func (b *shotBackend) env() []string {
	env := os.Environ()
	for _, s := range waylandSocketCandidates(b.r.runtime) {
		if _, err := os.Stat(s); err == nil {
			env = append(env, "WAYLAND_DISPLAY="+filepath.Base(s))
			break
		}
	}
	return append(env, "XDG_SESSION_TYPE=wayland", "QT_QPA_PLATFORM=wayland", "XDG_CURRENT_DESKTOP="+firstNonEmpty(os.Getenv("XDG_CURRENT_DESKTOP"), "KDE"))
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (b *shotBackend) Size() (int, int) {
	_, _, w, h, _ := desktopBounds(b.r.outputs)
	return w, h
}

func (b *shotBackend) tryTool(name string, args func(string) []string, maxW, quality int) ([]byte, int, int, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("%s is not installed", name)
	}
	dir := b.r.runtime
	if dir == "" {
		dir = os.TempDir()
	}
	out := filepath.Join(dir, fmt.Sprintf("bootbeam-shot-%d.png", time.Now().UnixNano()))
	defer os.Remove(out)
	cmd := exec.Command(path, args(out)...)
	cmd.Env = b.env()
	done := make(chan error, 1)
	var combined []byte
	go func() {
		var e error
		combined, e = cmd.CombinedOutput()
		done <- e
	}()
	select {
	case err = <-done:
	case <-time.After(15 * time.Second):
		cmd.Process.Kill()
		return nil, 0, 0, fmt.Errorf("%s timed out", name)
	}
	if err != nil {
		msg := strings.TrimSpace(string(combined))
		if len(msg) > 160 {
			msg = msg[:160]
		}
		return nil, 0, 0, fmt.Errorf("%s: %v %s", name, err, msg)
	}
	png, err := os.ReadFile(out)
	if err != nil || len(png) == 0 {
		return nil, 0, 0, fmt.Errorf("%s made no picture", name)
	}
	return pngToJPEG(png, maxW, quality)
}

func (b *shotBackend) Capture(maxW, quality int) ([]byte, int, int, error) {
	var errs []string
	if b.tool == "" || b.tool == kioskTool {
		jpg, w, h, err := b.r.kioskScreenshot(maxW, quality)
		if err == nil {
			b.tool = kioskTool
			return jpg, w, h, nil
		}
		errs = append(errs, kioskTool+": "+err.Error())
	}
	order := []string{}
	if b.tool != "" {
		order = append(order, b.tool) // the one that worked last time
	}
	for _, t := range shotTools {
		if t.name != b.tool {
			order = append(order, t.name)
		}
	}
	for _, name := range order {
		for _, t := range shotTools {
			if t.name != name {
				continue
			}
			jpg, w, h, err := b.tryTool(t.name, t.args, maxW, quality)
			if err == nil {
				b.tool = t.name
				return jpg, w, h, nil
			}
			errs = append(errs, err.Error())
		}
	}
	// Try the portal as well when a previously working tool fails now.
	if err := b.r.ensurePortal(); err == nil {
		jpg, w, h, err := portalScreenshot(b.r.dbus, maxW, quality)
		if err == nil {
			b.tool = "portal"
			return jpg, w, h, nil
		}
		errs = append(errs, "desktop portal: "+err.Error())
	} else {
		errs = append(errs, "desktop portal: "+err.Error())
	}
	return nil, 0, 0, fmt.Errorf("no screenshot tool worked (%s)", strings.Join(errs, "; "))
}

var errNoWaylandInput = fmt.Errorf("no input")

func (b *shotBackend) hasInput() bool                 { return false }
func (b *shotBackend) Move(x, y int) error            { return errNoWaylandInput }
func (b *shotBackend) Click(x, y int, s string) error { return errNoWaylandInput }
func (b *shotBackend) Wheel(x, y, amount int) error   { return errNoWaylandInput }
func (b *shotBackend) Key(name string) error          { return errNoWaylandInput }
func (b *shotBackend) Text(s string) error            { return errNoWaylandInput }
func (b *shotBackend) Close()                         { b.r.Close() }
