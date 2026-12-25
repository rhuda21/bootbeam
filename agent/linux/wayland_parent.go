package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Parent side of the generic Wayland connection: it starts the helper child
// as the desktop user, sends it requests and reads its events.

var (
	waylandDropUID = true
	waylandRunRoot = "/run/user"
	waylandExe     = "" // tests point this at a stand-in script
)

type waylandConn struct {
	cmd    *exec.Cmd
	in     io.WriteCloser
	frames string

	mu             sync.Mutex
	wmu            sync.Mutex
	ready          bool
	w, h           int
	capture        string
	inputAvailable bool
	failErr        string
	seq            int
	pending        map[int]chan waylandEvent
}

var (
	wconn           *waylandConn
	waylandRetry    time.Time
	waylandShotErr  string
	waylandErrMu    sync.Mutex
	waylandErrMsg   string
	waylandLastNote string
)

func noteWaylandError(msg string) {
	waylandErrMu.Lock()
	waylandErrMsg = msg
	changed := msg != waylandLastNote
	waylandLastNote = msg
	waylandErrMu.Unlock()
	if changed {
		log.Printf("Wayland remote screen: %s", msg)
	}
}

func clearWaylandError() {
	waylandErrMu.Lock()
	waylandErrMsg = ""
	waylandErrMu.Unlock()
}

func waylandErrText() string {
	waylandErrMu.Lock()
	defer waylandErrMu.Unlock()
	return waylandErrMsg
}

func hasWaylandSocket(dir string) bool {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range ents {
		n := e.Name()
		if !strings.HasPrefix(n, "wayland-") || strings.HasSuffix(n, ".lock") {
			continue
		}
		p := filepath.Join(dir, n)
		fi, err := os.Stat(p)
		if err != nil || fi.Mode()&os.ModeSocket == 0 {
			continue
		}
		// A stale socket file left behind by a dead compositor does not mean
		// the desktop is Wayland; only a live listener counts.
		c, err := net.DialTimeout("unix", p, 200*time.Millisecond)
		if err == nil {
			c.Close()
			return true
		}
	}
	return false
}

// waylandSession reports whether a logged-in desktop has a native Wayland
// compositor. On such a session Xwayland only shows X11 windows, so the helper
// must not present an Xwayland root-window capture as the desktop.
func waylandSession() bool {
	_, dir, ok := gnomeUser(waylandRunRoot)
	return ok && hasWaylandSocket(dir)
}

func waylandReady() bool {
	w := wconn
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ready && w.cmd != nil
}

func waylandSize() (int, int) {
	w := wconn
	if w == nil {
		return 0, 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.ready {
		return 0, 0
	}
	return w.w, w.h
}

func ensureWayland() {
	if w := wconn; w != nil {
		w.mu.Lock()
		alive := w.cmd != nil
		w.mu.Unlock()
		if alive {
			return
		}
		wconn = nil
	}
	if time.Now().Before(waylandRetry) {
		return
	}
	waylandRetry = time.Now().Add(20 * time.Second)
	uid, dir, ok := gnomeUser(waylandRunRoot)
	if !ok {
		return
	}
	exe := waylandExe
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			noteWaylandError(err.Error())
			return
		}
	}
	frames := filepath.Join(dir, "bootbeam-wayland")
	cmd := exec.Command(exe, "wayland-helper", frames)
	env := append(os.Environ(),
		"XDG_RUNTIME_DIR="+dir,
		"DBUS_SESSION_BUS_ADDRESS=unix:path="+filepath.Join(dir, "bus"))
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
	if waylandDropUID {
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
		noteWaylandError(err.Error())
		return
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		noteWaylandError(err.Error())
		return
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		noteWaylandError(err.Error())
		return
	}
	w := &waylandConn{
		cmd:     cmd,
		in:      in,
		frames:  frames,
		pending: map[int]chan waylandEvent{},
	}
	wconn = w
	go w.readLoop(out, &stderr)
}

func (w *waylandConn) deliver(ev waylandEvent) {
	w.mu.Lock()
	ch := w.pending[ev.ID]
	w.mu.Unlock()
	if ch != nil {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (w *waylandConn) readLoop(out io.ReadCloser, stderr *bytes.Buffer) {
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 4096), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev waylandEvent
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		switch ev.Event {
		case "ready":
			w.mu.Lock()
			w.ready = true
			w.w, w.h = ev.W, ev.H
			w.capture = ev.Capture
			w.inputAvailable = ev.Input
			w.failErr = ""
			w.mu.Unlock()
			clearWaylandError()
			log.Printf("Wayland remote screen ready (%dx%d, %s)", ev.W, ev.H, ev.Capture)
		case "error":
			if ev.ID != 0 {
				w.deliver(ev)
				continue
			}
			msg := ev.Msg
			if msg == "" {
				msg = "Wayland helper reported an error"
			}
			w.mu.Lock()
			w.failErr = msg
			w.mu.Unlock()
			noteWaylandError(msg)
		default:
			if ev.ID != 0 {
				w.deliver(ev)
			}
		}
	}
	err := w.cmd.Wait()
	w.mu.Lock()
	w.ready = false
	msg := w.failErr
	if msg == "" {
		msg = strings.TrimSpace(stderr.String())
		if len(msg) > 300 {
			msg = msg[len(msg)-300:]
		}
		if msg == "" && err != nil {
			msg = err.Error()
		}
	}
	stopped := waylandEvent{Event: "done", OK: false, Msg: "Wayland helper stopped"}
	if msg != "" {
		stopped.Msg += ": " + msg
	}
	for id, ch := range w.pending {
		select {
		case ch <- stopped:
		default:
		}
		delete(w.pending, id)
	}
	w.mu.Unlock()
	if msg != "" {
		noteWaylandError(msg)
	} else {
		log.Printf("Wayland remote screen stopped: %v", err)
	}
	w.mu.Lock()
	w.cmd = nil
	w.mu.Unlock()
}

func (w *waylandConn) forget(id int) {
	w.mu.Lock()
	delete(w.pending, id)
	w.mu.Unlock()
}

func (w *waylandConn) setSize(wd, ht int) {
	if wd <= 0 || ht <= 0 {
		return
	}
	w.mu.Lock()
	w.w, w.h = wd, ht
	w.mu.Unlock()
}

func waylandCall(req waylandRequest, timeout time.Duration) (waylandEvent, error) {
	w := wconn
	if w == nil {
		return waylandEvent{}, fmt.Errorf("Wayland helper is not running")
	}
	w.mu.Lock()
	if w.cmd == nil {
		w.mu.Unlock()
		return waylandEvent{}, fmt.Errorf("Wayland helper is not running")
	}
	w.seq++
	req.ID = w.seq
	ch := make(chan waylandEvent, 1)
	w.pending[req.ID] = ch
	w.mu.Unlock()

	b, err := json.Marshal(req)
	if err != nil {
		w.forget(req.ID)
		return waylandEvent{}, err
	}
	b = append(b, '\n')
	w.wmu.Lock()
	_, err = w.in.Write(b)
	w.wmu.Unlock()
	if err != nil {
		w.forget(req.ID)
		return waylandEvent{}, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case ev := <-ch:
		return ev, nil
	case <-timer.C:
		w.forget(req.ID)
		return waylandEvent{}, fmt.Errorf("Wayland helper did not answer in time")
	}
}

func waylandFrame(maxW, quality int) ([]byte, error) {
	w := wconn
	if w == nil || !waylandReady() {
		return nil, fmt.Errorf("Wayland remote screen is not ready")
	}
	ev, err := waylandCall(waylandRequest{Op: "shot", MaxW: maxW, Quality: quality}, 12*time.Second)
	if err != nil {
		return nil, err
	}
	if !ev.OK {
		msg := ev.Msg
		if msg == "" {
			msg = "Wayland screenshot failed"
		}
		return nil, fmt.Errorf("%s", msg)
	}
	w.setSize(ev.W, ev.H)
	jpg, err := readWaylandFrame(filepath.Join(w.frames, "current.jpg"))
	if err != nil {
		return nil, err
	}
	if len(jpg) < 4 || jpg[len(jpg)-2] != 0xff || jpg[len(jpg)-1] != 0xd9 {
		return nil, fmt.Errorf("Wayland screenshot is incomplete")
	}
	return jpg, nil
}

// readWaylandFrame reads the child's shared frame file. The helper writes it
// as the desktop user, so the root parent refuses symlinks and oversized
// files instead of following a path the user could have swapped.
func readWaylandFrame(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("Wayland screenshot is not a regular file")
	}
	const maxFrame = 16 << 20
	if fi.Size() <= 0 || fi.Size() > maxFrame {
		return nil, fmt.Errorf("Wayland screenshot has a bad size (%d bytes)", fi.Size())
	}
	jpg, err := io.ReadAll(io.LimitReader(f, maxFrame+1))
	if err != nil {
		return nil, err
	}
	if len(jpg) > maxFrame {
		return nil, fmt.Errorf("Wayland screenshot is too large")
	}
	return jpg, nil
}

func waylandInput(c command) error {
	w := wconn
	if w == nil || !waylandReady() {
		return fmt.Errorf("Wayland remote screen is not ready")
	}
	w.mu.Lock()
	noInput, sw, sh := !w.inputAvailable, w.w, w.h
	w.mu.Unlock()
	if noInput {
		// The compositor has no input interface for programs: use a virtual
		// keyboard and mouse made with /dev/uinput.
		return uinputInput(c, sw, sh)
	}
	ev, err := waylandCall(waylandRequest{
		Op: c.Type, X: c.X, Y: c.Y, Button: c.Button,
		Key: c.Key, Text: c.Text, Amount: c.Amount,
	}, 3*time.Second)
	if err != nil {
		return err
	}
	w.setSize(ev.W, ev.H)
	if !ev.OK {
		if ev.Msg != "" {
			return fmt.Errorf("%s", ev.Msg)
		}
		return fmt.Errorf("Wayland input failed")
	}
	return nil
}
