package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// The generic Wayland helper is a child process of the same binary, running
// as the desktop user so it can open that user's Wayland socket and session
// bus. The parent and child exchange one JSON object per line over
// stdin/stdout; pictures are written atomically to a shared file.

type waylandRequest struct {
	ID      int    `json:"id,omitempty"`
	Op      string `json:"op"`
	X       int    `json:"x,omitempty"`
	Y       int    `json:"y,omitempty"`
	Button  string `json:"button,omitempty"`
	Key     string `json:"key,omitempty"`
	Text    string `json:"text,omitempty"`
	Amount  int    `json:"amount,omitempty"`
	MaxW    int    `json:"maxw,omitempty"`
	Quality int    `json:"quality,omitempty"`
}

type waylandEvent struct {
	Event   string `json:"event"`
	ID      int    `json:"id,omitempty"`
	OK      bool   `json:"ok,omitempty"`
	Msg     string `json:"msg,omitempty"`
	W       int    `json:"w,omitempty"`
	H       int    `json:"h,omitempty"`
	Capture string `json:"capture,omitempty"`
	Input   bool   `json:"input,omitempty"`
}

type remoteBackend interface {
	Size() (int, int)
	Capture(maxW, quality int) ([]byte, int, int, error)
	Move(x, y int) error
	Click(x, y int, button string) error
	Wheel(x, y, amount int) error
	Key(name string) error
	Text(s string) error
	Close()
}

type wlRuntime struct {
	conn     *wlConn
	runtime  string
	registry uint32
	globals  []wlGlobal
	outputs  []*wlOutput

	seat       uint32
	shm        uint32
	xdgMgr     uint32
	screencopy uint32
	vptrMgr    uint32
	vkeyMgr    uint32
	fakeInput  uint32
	kdeVersion uint32

	dbus       *dbusConn
	dbusPortal bool
	shellBus   *dbusConn // GNOME Kiosk's screenshot service, see kiosk.go
}

func (r *wlRuntime) Close() {
	if r == nil {
		return
	}
	if r.conn != nil {
		r.conn.Close()
	}
	if r.dbus != nil {
		r.dbus.Close()
	}
	r.closeKioskBus()
}

func waylandSocketCandidates(runtimeDir string) []string {
	var out []string
	add := func(p string) {
		for _, q := range out {
			if q == p {
				return
			}
		}
		out = append(out, p)
	}
	wd := strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY"))
	if wd != "" {
		if filepath.IsAbs(wd) {
			add(wd)
		} else if runtimeDir != "" {
			add(filepath.Join(runtimeDir, wd))
		}
	}
	if runtimeDir != "" {
		add(filepath.Join(runtimeDir, "wayland-0"))
		ents, err := os.ReadDir(runtimeDir)
		if err == nil {
			var names []string
			for _, e := range ents {
				n := e.Name()
				if strings.HasPrefix(n, "wayland-") && !strings.HasSuffix(n, ".lock") {
					names = append(names, n)
				}
			}
			sort.Strings(names)
			for _, n := range names {
				add(filepath.Join(runtimeDir, n))
			}
		}
	}
	return out
}

func dbusSocketPath(runtimeDir string) string {
	addr := strings.TrimSpace(os.Getenv("DBUS_SESSION_BUS_ADDRESS"))
	for _, part := range strings.Split(addr, ";") {
		if !strings.HasPrefix(part, "unix:") {
			continue
		}
		for _, kv := range strings.Split(strings.TrimPrefix(part, "unix:"), ",") {
			if strings.HasPrefix(kv, "path=") {
				p := strings.TrimPrefix(kv, "path=")
				if u, err := url.PathUnescape(p); err == nil {
					p = u
				}
				if p != "" {
					return p
				}
			}
		}
	}
	if runtimeDir != "" {
		return filepath.Join(runtimeDir, "bus")
	}
	return ""
}

func openWaylandRuntime() (*wlRuntime, error) {
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	var conn *wlConn
	var last error
	for _, sock := range waylandSocketCandidates(runtimeDir) {
		c, err := dialWayland(sock)
		if err == nil {
			conn = c
			break
		}
		last = err
	}
	if conn == nil {
		if last == nil {
			last = fmt.Errorf("no Wayland socket found")
		}
		return nil, last
	}
	r := &wlRuntime{conn: conn, runtime: runtimeDir}
	fail := func(err error) (*wlRuntime, error) {
		r.Close()
		return nil, err
	}
	registry, globals, err := conn.globals()
	if err != nil {
		return fail(err)
	}
	r.registry, r.globals = registry, globals

	var outputs []wlGlobal
	var shmG, seatG, xdgG, scG, vptrG, vkeyG, fiG *wlGlobal
	for i := range globals {
		g := &globals[i]
		switch g.Iface {
		case "wl_output":
			outputs = append(outputs, *g)
		case "wl_shm":
			if shmG == nil {
				shmG = g
			}
		case "wl_seat":
			if seatG == nil {
				seatG = g
			}
		case "zxdg_output_manager_v1":
			if xdgG == nil {
				xdgG = g
			}
		case "zwlr_screencopy_manager_v1":
			if scG == nil {
				scG = g
			}
		case "zwlr_virtual_pointer_manager_v1":
			if vptrG == nil {
				vptrG = g
			}
		case "zwp_virtual_keyboard_manager_v1":
			if vkeyG == nil {
				vkeyG = g
			}
		case "org_kde_kwin_fake_input":
			if fiG == nil {
				fiG = g
			}
		}
	}

	ignore := func(uint16, *wlArgs) {}
	if seatG != nil {
		id, _, err := conn.bind(registry, *seatG, 7, ignore)
		if err != nil {
			return fail(err)
		}
		r.seat = id
	}
	if shmG != nil {
		id, _, err := conn.bind(registry, *shmG, 1, ignore)
		if err != nil {
			return fail(err)
		}
		r.shm = id
	}
	for _, g := range outputs {
		o := &wlOutput{}
		if err := conn.bindOutput(registry, g, o); err != nil {
			return fail(err)
		}
		r.outputs = append(r.outputs, o)
	}
	if xdgG != nil {
		id, _, err := conn.bind(registry, *xdgG, 2, ignore)
		if err != nil {
			return fail(err)
		}
		r.xdgMgr = id
		for _, o := range r.outputs {
			if err := conn.bindXdgOutput(id, o); err != nil {
				return fail(err)
			}
		}
	}
	if scG != nil {
		id, _, err := conn.bind(registry, *scG, 1, ignore)
		if err != nil {
			return fail(err)
		}
		r.screencopy = id
	}
	if vptrG != nil {
		id, _, err := conn.bind(registry, *vptrG, 1, ignore)
		if err != nil {
			return fail(err)
		}
		r.vptrMgr = id
	}
	if vkeyG != nil {
		id, _, err := conn.bind(registry, *vkeyG, 1, ignore)
		if err != nil {
			return fail(err)
		}
		r.vkeyMgr = id
	}
	if fiG != nil {
		id, ver, err := conn.bind(registry, *fiG, 5, ignore)
		if err != nil {
			return fail(err)
		}
		r.fakeInput, r.kdeVersion = id, ver
	}
	if err := conn.roundtrip(); err != nil {
		return fail(err)
	}
	return r, nil
}

// ensurePortal connects to the session bus and checks that the desktop portal
// is running. KDE's screenshot capture needs it; other backends do not.
func (r *wlRuntime) ensurePortal() error {
	if d := r.dbus; d != nil {
		if !d.isDead() && r.dbusPortal {
			return nil
		}
		r.dbus = nil
		r.dbusPortal = false
		d.Close()
	}
	busPath := dbusSocketPath(r.runtime)
	if busPath == "" {
		return fmt.Errorf("no session bus")
	}
	d, err := dialDBus(busPath)
	if err != nil {
		return err
	}
	if err := d.dbusHello(); err != nil {
		d.Close()
		return err
	}
	owner, err := d.dbusNameHasOwner("org.freedesktop.portal.Desktop")
	if err != nil {
		d.Close()
		return err
	}
	if !owner {
		d.Close()
		return fmt.Errorf("desktop portal is not running")
	}
	r.dbus, r.dbusPortal = d, true
	return nil
}

func (r *wlRuntime) openBackend() (remoteBackend, string, error) {
	if r.screencopy != 0 && r.shm != 0 {
		b, err := newWlrootsBackend(r)
		if err != nil {
			return nil, "", err
		}
		return b, "wlr-screencopy", nil
	}
	if r.fakeInput != 0 {
		if err := r.ensurePortal(); err != nil {
			return nil, "", fmt.Errorf("KDE input is available but the desktop portal screenshot service is not: %v", err)
		}
		b, err := newKDEBackend(r)
		if err != nil {
			return nil, "", err
		}
		return b, "kde-portal", nil
	}
	// Plasma 6 and others offer neither of the interfaces above to ordinary
	// programs: take the picture with the desktop's own screenshot tool.
	b, capture, err := newShotBackend(r)
	if err != nil {
		var names []string
		for _, g := range r.globals {
			names = append(names, g.Iface)
		}
		return nil, "", fmt.Errorf("this Wayland compositor (%s) offers no supported screen capture: %v [protocols: %s]",
			firstNonEmpty(os.Getenv("XDG_CURRENT_DESKTOP"), "unknown desktop"), err, strings.Join(names, " "))
	}
	return b, capture, nil
}

func emitWayland(v waylandEvent) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	b = append(b, '\n')
	_, _ = os.Stdout.Write(b)
}

func writeWaylandFrame(path string, jpg []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, jpg, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func runWaylandChild(args []string) int {
	log.SetFlags(0)
	log.SetPrefix("bootbeam-wayland: ")
	frames := ""
	if len(args) > 0 {
		frames = args[0]
	}
	if frames == "" {
		rt := os.Getenv("XDG_RUNTIME_DIR")
		if rt == "" {
			rt = os.TempDir()
		}
		frames = filepath.Join(rt, "bootbeam-wayland-frames")
	}
	if err := os.MkdirAll(frames, 0o700); err != nil {
		emitWayland(waylandEvent{Event: "error", Msg: "cannot create frame folder: " + err.Error()})
		return 1
	}
	r, err := openWaylandRuntime()
	if err != nil {
		emitWayland(waylandEvent{Event: "error", Msg: err.Error()})
		return 1
	}
	backend, capture, err := r.openBackend()
	if err != nil {
		r.Close()
		emitWayland(waylandEvent{Event: "error", Msg: err.Error()})
		return 1
	}
	defer backend.Close()
	// If the compositor goes away, exit so the parent can start a new helper
	// when a desktop appears again.
	go func() {
		<-r.conn.done
		os.Exit(0)
	}()
	w, h := backend.Size()
	if w <= 0 || h <= 0 {
		emitWayland(waylandEvent{Event: "error", Msg: "Wayland desktop reports no screen size"})
		return 1
	}
	// Both backends implement hasInput; a false value only means capture is
	// ready and input commands will report their own error.
	inputOK := false
	if hi, ok := backend.(interface{ hasInput() bool }); ok {
		inputOK = hi.hasInput()
	}
	emitWayland(waylandEvent{Event: "ready", W: w, H: h, Capture: capture, Input: inputOK})

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 4096), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req waylandRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			emitWayland(waylandEvent{Event: "done", OK: false, Msg: "bad Wayland command: " + err.Error()})
			continue
		}
		ev := handleWaylandRequest(backend, req, frames)
		emitWayland(ev)
	}
	return 0
}

func handleWaylandRequest(backend remoteBackend, req waylandRequest, frames string) waylandEvent {
	errEvent := func(err error) waylandEvent {
		return waylandEvent{Event: "done", ID: req.ID, OK: false, Msg: err.Error()}
	}
	switch req.Op {
	case "shot":
		maxW := req.MaxW
		if maxW <= 0 {
			maxW = maxShotW
		}
		q := req.Quality
		if q <= 0 {
			q = jpegQ
		}
		jpg, _, _, err := backend.Capture(maxW, q)
		if err != nil {
			return errEvent(err)
		}
		if err := writeWaylandFrame(filepath.Join(frames, "current.jpg"), jpg); err != nil {
			return errEvent(err)
		}
		w, h := backend.Size()
		return waylandEvent{Event: "shot", ID: req.ID, OK: true, W: w, H: h}
	case "move":
		if err := backend.Move(req.X, req.Y); err != nil {
			return errEvent(err)
		}
	case "click":
		if err := backend.Click(req.X, req.Y, req.Button); err != nil {
			return errEvent(err)
		}
	case "wheel":
		if err := backend.Wheel(req.X, req.Y, req.Amount); err != nil {
			return errEvent(err)
		}
	case "key":
		if err := backend.Key(req.Key); err != nil {
			return errEvent(err)
		}
	case "text":
		if err := backend.Text(req.Text); err != nil {
			return errEvent(err)
		}
	default:
		return errEvent(fmt.Errorf("unknown Wayland command %q", req.Op))
	}
	return waylandEvent{Event: "done", ID: req.ID, OK: true}
}
