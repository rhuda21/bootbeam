package main

import (
	"bufio"
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// GNOME on Wayland has no X server to read the screen from, but GNOME's own
// compositor offers a screen-cast and a remote-input interface on the session
// bus that a program in the user's own session may use without a permission
// prompt. A small Python helper (gnome_helper.py, run as the desktop user)
// talks to it; this file starts it, reads the pictures it writes and sends it
// the clicks and keys. Anything else - an X11 session, KDE, a missing python3
// or gst-launch-1.0 - keeps using the X11 code in x11.go.

//go:embed gnome_helper.py
var gnomeHelperPy string

var (
	gnomeInterp  = "python3"   // tests replace these
	gnomeDropUID = true        // run the helper as the desktop user
	gnomeRunRoot = "/run/user" // where the per-user runtime folders are
	gnomeWorkDir = "/run/bootbeam-gnome"
)

type gnomeConn struct {
	cmd    *exec.Cmd
	in     io.WriteCloser
	frames string
	mu     sync.Mutex
	ready  bool
	w, h   int
	err    string
}

var (
	gnome      *gnomeConn
	gnomeRetry time.Time
	gnomeLast  string
)

// gnomeUser finds the desktop user's runtime folder: the user that has a
// session bus there. The first such user is the one logged in. Root counts only
// with a running Wayland desktop, as in openSUSE Leap 16's installer.
func gnomeUser(root string) (uid int, dir string, ok bool) {
	ents, err := os.ReadDir(root)
	if err != nil {
		return 0, "", false
	}
	var uids []int
	for _, e := range ents {
		n, err := strconv.Atoi(e.Name())
		if err != nil || n <= 0 {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, e.Name(), "bus")); err == nil {
			uids = append(uids, n)
		}
	}
	sort.Ints(uids)
	for _, n := range uids { // normal users first, system accounts (gdm) last
		if n >= 1000 {
			return n, filepath.Join(root, strconv.Itoa(n)), true
		}
	}
	rootDir := filepath.Join(root, "0")
	if _, err := os.Stat(filepath.Join(rootDir, "bus")); err == nil && hasWaylandSocket(rootDir) {
		return 0, rootDir, true
	}
	if len(uids) == 0 {
		return 0, "", false
	}
	return uids[0], filepath.Join(root, strconv.Itoa(uids[0])), true
}

func gnomeReady() bool {
	if gnome == nil {
		return false
	}
	gnome.mu.Lock()
	defer gnome.mu.Unlock()
	return gnome.ready
}

func gnomeAlive() bool {
	if gnome == nil {
		return false
	}
	gnome.mu.Lock()
	defer gnome.mu.Unlock()
	return gnome.cmd != nil
}

func gnomeSize() (int, int) {
	if gnome == nil {
		return 0, 0
	}
	gnome.mu.Lock()
	defer gnome.mu.Unlock()
	return gnome.w, gnome.h
}

// ensureGnome starts the helper when the X11 route cannot show the screen.
func ensureGnome() {
	if gnome != nil {
		gnome.mu.Lock()
		dead := gnome.cmd == nil
		gnome.mu.Unlock()
		if !dead {
			return
		}
		gnome = nil
	}
	if time.Now().Before(gnomeRetry) {
		return
	}
	gnomeRetry = time.Now().Add(20 * time.Second)
	if _, err := exec.LookPath(gnomeInterp); err != nil {
		return
	}
	if _, err := exec.LookPath("gst-launch-1.0"); err != nil {
		return
	}
	uid, dir, ok := gnomeUser(gnomeRunRoot)
	if !ok {
		return
	}
	if err := os.MkdirAll(gnomeWorkDir, 0o755); err != nil {
		return
	}
	script := filepath.Join(gnomeWorkDir, "gnome_helper.py")
	if err := os.WriteFile(script, []byte(gnomeHelperPy), 0o644); err != nil {
		return
	}
	g := &gnomeConn{frames: filepath.Join(dir, "bootbeam-frames")}
	cmd := exec.Command(gnomeInterp, script, g.frames)
	env := append(os.Environ(),
		"XDG_RUNTIME_DIR="+dir,
		"DBUS_SESSION_BUS_ADDRESS=unix:path="+filepath.Join(dir, "bus"))
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
	if gnomeDropUID {
		gid := uid
		if u, err := user.LookupId(strconv.Itoa(uid)); err == nil {
			if n, err := strconv.Atoi(u.Gid); err == nil {
				gid = n
			}
			env = append(env, "HOME="+u.HomeDir, "USER="+u.Username)
		}
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}
	}
	cmd.Env = env
	in, err := cmd.StdinPipe()
	if err != nil {
		return
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		g.err = err.Error()
		return
	}
	g.cmd, g.in = cmd, in
	gnome = g
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			var ev struct {
				Event string `json:"event"`
				W, H  int
				Msg   string `json:"msg"`
				Op    string `json:"op"`
			}
			if json.Unmarshal(sc.Bytes(), &ev) != nil {
				continue
			}
			g.mu.Lock()
			switch ev.Event {
			case "ready":
				g.ready, g.w, g.h = true, ev.W, ev.H
				log.Printf("GNOME screen cast ready (%dx%d)", ev.W, ev.H)
			case "error":
				g.err = ev.Msg
			case "input-error":
				g.err = ev.Op + ": " + ev.Msg
			}
			g.mu.Unlock()
		}
		err := cmd.Wait()
		g.mu.Lock()
		g.ready, g.cmd = false, nil
		msg := g.err
		if msg == "" {
			msg = stderr.String()
		}
		if len(msg) > 300 {
			msg = msg[len(msg)-300:]
		}
		g.mu.Unlock()
		if msg != gnomeLast {
			gnomeLast = msg
			log.Printf("GNOME screen cast stopped: %v %s", err, msg)
		}
	}()
}

// gnomeFrame returns the newest complete picture the helper has written.
func gnomeFrame() ([]byte, error) {
	if gnome == nil {
		return nil, fmt.Errorf("no GNOME screen cast")
	}
	ents, err := os.ReadDir(gnome.frames)
	if err != nil {
		return nil, err
	}
	type f struct {
		name string
		mod  time.Time
	}
	var fs []f
	for _, e := range ents {
		if filepath.Ext(e.Name()) != ".jpg" {
			continue
		}
		if st, err := e.Info(); err == nil && st.Size() > 0 {
			fs = append(fs, f{e.Name(), st.ModTime()})
		}
	}
	sort.Slice(fs, func(i, j int) bool {
		if fs[i].mod.Equal(fs[j].mod) {
			return fs[i].name > fs[j].name
		}
		return fs[i].mod.After(fs[j].mod)
	})
	for _, c := range fs { // a half-written file lacks the end marker: try the next one
		b, err := os.ReadFile(filepath.Join(gnome.frames, c.name))
		if err == nil && len(b) > 4 && b[len(b)-2] == 0xff && b[len(b)-1] == 0xd9 {
			return b, nil
		}
	}
	return nil, fmt.Errorf("no complete picture yet")
}

func (g *gnomeConn) send(v map[string]any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.in == nil {
		return fmt.Errorf("GNOME helper is not running")
	}
	_, err = g.in.Write(append(b, '\n'))
	return err
}

// gnomeInput carries out a click, move, wheel, key or text command.
func gnomeInput(c command) error {
	g := gnome
	if g == nil {
		return fmt.Errorf("no GNOME screen cast")
	}
	move := func() error { return g.send(map[string]any{"op": "move", "x": c.X, "y": c.Y}) }
	tap := func(ks uint32) error {
		if err := g.send(map[string]any{"op": "key", "keysym": ks, "down": true}); err != nil {
			return err
		}
		return g.send(map[string]any{"op": "key", "keysym": ks, "down": false})
	}
	switch c.Type {
	case "move":
		return move()
	case "click":
		btn := c.Button
		if btn == "" {
			btn = "left"
		}
		if err := move(); err != nil {
			return err
		}
		if err := g.send(map[string]any{"op": "button", "button": btn, "down": true}); err != nil {
			return err
		}
		time.Sleep(40 * time.Millisecond)
		return g.send(map[string]any{"op": "button", "button": btn, "down": false})
	case "wheel":
		if err := move(); err != nil {
			return err
		}
		n := c.Amount
		if n == 0 {
			n = 1
		}
		if n > 10 {
			n = 10
		} else if n < -10 {
			n = -10
		}
		return g.send(map[string]any{"op": "axis", "steps": -n}) // up is negative for GNOME
	case "key":
		ks, ok := keySyms[strings.ToLower(strings.TrimSpace(c.Key))]
		if !ok {
			return fmt.Errorf("unknown key %q", c.Key)
		}
		return tap(ks)
	case "text":
		for _, r := range c.Text {
			var ks uint32
			switch {
			case r == '\n' || r == '\r':
				ks = 0xff0d
			case r == '\t':
				ks = 0xff09
			case r >= 0x20 && r <= 0x7e, r >= 0xa0 && r <= 0xff:
				ks = uint32(r)
			case r > 0xff:
				ks = 0x01000000 + uint32(r)
			default:
				continue
			}
			if err := tap(ks); err != nil {
				return err
			}
			time.Sleep(8 * time.Millisecond)
		}
		return nil
	}
	return fmt.Errorf("unknown command %s", c.Type)
}
