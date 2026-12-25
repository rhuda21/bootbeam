package main

import (
	"encoding/binary"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// A tiny fake Wayland compositor for tests. It speaks just enough of the
// protocol used by the helper: registry and sync, outputs with xdg-output,
// wl_shm, wlr-screencopy, wlroots virtual input and KDE fake input.

type fakeWlOutputSpec struct {
	lx, ly, lw, lh int
	capW, capH     int
	scale          int
	transform      int
}

type fakeWlCaps struct {
	shm, seat, xdg, screencopy, vptr, vkey, fakeInput bool
	outputs                                           []fakeWlOutputSpec
}

func fakeOutput(lx, ly, lw, lh int) fakeWlOutputSpec {
	return fakeWlOutputSpec{lx: lx, ly: ly, lw: lw, lh: lh, capW: lw, capH: lh, scale: 1}
}

type fakeWlGlobal struct {
	name    uint32
	iface   string
	version uint32
}

type fakeWlReq struct {
	iface string
	obj   uint32
	op    uint16
	args  []byte
}

type fakeWlBuffer struct {
	fd, offset, w, h, stride int
	format                   uint32
}

type fakeWlServer struct {
	dir  string
	path string
	ln   *net.UnixListener
	caps fakeWlCaps
	done chan struct{}

	mu             sync.Mutex
	conn           *net.UnixConn
	reqs           []fakeWlReq
	srvErr         error
	poolFDs        []int
	keymapSizes    []int
	keymapStartsOK []bool
}

func startFakeWl(t *testing.T, caps fakeWlCaps) *fakeWlServer {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "wayland-test")
	addr, err := net.ResolveUnixAddr("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.ListenUnix("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeWlServer{dir: dir, path: path, ln: ln, caps: caps, done: make(chan struct{})}
	go s.serve()
	t.Cleanup(s.Close)
	return s
}

func (s *fakeWlServer) Close() {
	s.ln.Close()
	s.mu.Lock()
	c := s.conn
	s.conn = nil
	s.mu.Unlock()
	if c != nil {
		c.Close()
	}
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
	}
	s.mu.Lock()
	fds := s.poolFDs
	s.poolFDs = nil
	s.mu.Unlock()
	for _, fd := range fds {
		syscall.Close(fd)
	}
}

func (s *fakeWlServer) setErr(err error) {
	s.mu.Lock()
	if s.srvErr == nil {
		s.srvErr = err
	}
	s.mu.Unlock()
}

func (s *fakeWlServer) serverErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.srvErr
}

func (s *fakeWlServer) keepFD(fd int) {
	s.mu.Lock()
	s.poolFDs = append(s.poolFDs, fd)
	s.mu.Unlock()
}

func (s *fakeWlServer) requests(iface string, op int) []fakeWlReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []fakeWlReq
	for _, r := range s.reqs {
		if (iface == "" || r.iface == iface) && (op < 0 || int(r.op) == op) {
			out = append(out, r)
		}
	}
	return out
}

func (s *fakeWlServer) keymapInfo() ([]int, []bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.keymapSizes...), append([]bool(nil), s.keymapStartsOK...)
}

type fakeWlConn struct {
	c   *net.UnixConn
	buf []byte
	fds []int
}

func (f *fakeWlConn) readMore() error {
	tmp := make([]byte, 64<<10)
	oob := make([]byte, syscall.CmsgSpace(4*16))
	n, oobn, _, _, err := f.c.ReadMsgUnix(tmp, oob)
	if err != nil {
		return err
	}
	f.buf = append(f.buf, tmp[:n]...)
	if oobn > 0 {
		cms, err := syscall.ParseSocketControlMessage(oob[:oobn])
		if err != nil {
			return err
		}
		for i := range cms {
			fds, err := syscall.ParseUnixRights(&cms[i])
			if err != nil {
				return err
			}
			f.fds = append(f.fds, fds...)
		}
	}
	return nil
}

func (f *fakeWlConn) readMsg() (uint32, uint16, []byte, error) {
	for len(f.buf) < 8 {
		if err := f.readMore(); err != nil {
			return 0, 0, nil, err
		}
	}
	id := binary.LittleEndian.Uint32(f.buf[:4])
	so := binary.LittleEndian.Uint32(f.buf[4:8])
	size := int(so >> 16)
	op := uint16(so)
	if size < 8 || size%4 != 0 {
		return 0, 0, nil, fmt.Errorf("fake Wayland: bad message size %d", size)
	}
	for len(f.buf) < size {
		if err := f.readMore(); err != nil {
			return 0, 0, nil, err
		}
	}
	args := append([]byte(nil), f.buf[8:size]...)
	f.buf = f.buf[size:]
	return id, op, args, nil
}

func (f *fakeWlConn) popFD() (int, error) {
	if len(f.fds) == 0 {
		return -1, fmt.Errorf("fake Wayland: expected a file descriptor")
	}
	fd := f.fds[0]
	f.fds = f.fds[1:]
	return fd, nil
}

type fakeWlState struct {
	objects          map[uint32]string
	globals          []fakeWlGlobal
	byName           map[uint32]fakeWlGlobal
	outs             []fakeWlOutputSpec
	outputByGlobal   map[uint32]*fakeWlOutputSpec
	outputByObj      map[uint32]*fakeWlOutputSpec
	poolFD           map[uint32]int
	buffers          map[uint32]fakeWlBuffer
	frameOutput      map[uint32]uint32
	nextOutputGlobal uint32
}

func newFakeWlState(caps fakeWlCaps) *fakeWlState {
	st := &fakeWlState{
		objects:        map[uint32]string{},
		byName:         map[uint32]fakeWlGlobal{},
		outs:           append([]fakeWlOutputSpec(nil), caps.outputs...),
		outputByGlobal: map[uint32]*fakeWlOutputSpec{},
		outputByObj:    map[uint32]*fakeWlOutputSpec{},
		poolFD:         map[uint32]int{},
		buffers:        map[uint32]fakeWlBuffer{},
		frameOutput:    map[uint32]uint32{},
	}
	add := func(iface string, version uint32) fakeWlGlobal {
		g := fakeWlGlobal{name: uint32(len(st.globals) + 1), iface: iface, version: version}
		st.globals = append(st.globals, g)
		st.byName[g.name] = g
		return g
	}
	if caps.shm {
		add("wl_shm", 1)
	}
	if caps.seat {
		add("wl_seat", 7)
	}
	for i := range st.outs {
		g := add("wl_output", 4)
		st.outputByGlobal[g.name] = &st.outs[i]
	}
	if caps.xdg {
		add("zxdg_output_manager_v1", 3)
	}
	if caps.screencopy {
		add("zwlr_screencopy_manager_v1", 3)
	}
	if caps.vptr {
		add("zwlr_virtual_pointer_manager_v1", 2)
	}
	if caps.vkey {
		add("zwp_virtual_keyboard_manager_v1", 1)
	}
	if caps.fakeInput {
		add("org_kde_kwin_fake_input", 5)
	}
	_ = st.nextOutputGlobal
	return st
}

func wlServerSend(c *net.UnixConn, id uint32, op uint16, m *wlMsg) error {
	if m == nil {
		m = &wlMsg{}
	}
	b := make([]byte, 8, 8+len(m.b))
	binary.LittleEndian.PutUint32(b, id)
	binary.LittleEndian.PutUint32(b[4:], uint32(8+len(m.b))<<16|uint32(op))
	b = append(b, m.b...)
	for len(b) > 0 {
		n, err := c.Write(b)
		if err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

func (s *fakeWlServer) serve() {
	defer close(s.done)
	conn, err := s.ln.AcceptUnix()
	if err != nil {
		return
	}
	s.mu.Lock()
	s.conn = conn
	s.mu.Unlock()
	defer conn.Close()
	st := newFakeWlState(s.caps)
	sc := &fakeWlConn{c: conn}
	for {
		id, op, args, err := sc.readMsg()
		if err != nil {
			return
		}
		iface := st.objects[id]
		if id == wlDisplayID {
			iface = "wl_display"
		}
		s.mu.Lock()
		s.reqs = append(s.reqs, fakeWlReq{iface: iface, obj: id, op: op, args: append([]byte(nil), args...)})
		s.mu.Unlock()
		if err := s.dispatch(conn, st, sc, id, iface, op, args); err != nil {
			s.setErr(err)
			return
		}
	}
}

func (s *fakeWlServer) dispatch(conn *net.UnixConn, st *fakeWlState, sc *fakeWlConn, id uint32, iface string, op uint16, args []byte) error {
	send := func(obj uint32, op uint16, m *wlMsg) error {
		return wlServerSend(conn, obj, op, m)
	}
	switch iface {
	case "wl_display":
		a := &wlArgs{b: args}
		switch op {
		case 0: // sync
			cb := a.Uint()
			st.objects[cb] = "wl_callback"
			if err := send(cb, 0, (&wlMsg{}).Uint(1)); err != nil {
				return err
			}
			delete(st.objects, cb)
			return send(wlDisplayID, 1, (&wlMsg{}).Uint(cb))
		case 1: // get_registry
			reg := a.Uint()
			st.objects[reg] = "wl_registry"
			for _, g := range st.globals {
				if err := send(reg, 0, (&wlMsg{}).Uint(g.name).String(g.iface).Uint(g.version)); err != nil {
					return err
				}
			}
		default:
			return fmt.Errorf("fake Wayland: unexpected wl_display opcode %d", op)
		}
	case "wl_registry":
		if op != 0 {
			return fmt.Errorf("fake Wayland: unexpected wl_registry opcode %d", op)
		}
		a := &wlArgs{b: args}
		name := a.Uint()
		giface := a.String()
		_ = a.Uint()
		newID := a.Uint()
		g, ok := st.byName[name]
		if !ok || g.iface != giface {
			return fmt.Errorf("fake Wayland: bind of unknown global %d %q", name, giface)
		}
		st.objects[newID] = giface
		switch giface {
		case "wl_output":
			spec := st.outputByGlobal[name]
			if spec == nil {
				return fmt.Errorf("fake Wayland: no output for global %d", name)
			}
			st.outputByObj[newID] = spec
			scale := spec.scale
			if scale < 1 {
				scale = 1
			}
			mw, mh := spec.lw*scale, spec.lh*scale
			if err := send(newID, 0, (&wlMsg{}).Int(int32(spec.lx)).Int(int32(spec.ly)).
				Int(int32(mw*10)).Int(int32(mh*10)).Int(0).
				String("BOOTBEAM").String("Fake display").Int(int32(spec.transform))); err != nil {
				return err
			}
			if err := send(newID, 1, (&wlMsg{}).Uint(1).Int(int32(mw)).Int(int32(mh)).Int(60000)); err != nil {
				return err
			}
			if err := send(newID, 3, (&wlMsg{}).Int(int32(scale))); err != nil {
				return err
			}
			return send(newID, 2, nil)
		case "wl_seat":
			return send(newID, 0, (&wlMsg{}).Uint(3)) // pointer + keyboard
		case "wl_shm":
			if err := send(newID, 0, (&wlMsg{}).Uint(0)); err != nil {
				return err
			}
			return send(newID, 0, (&wlMsg{}).Uint(1))
		}
	case "zxdg_output_manager_v1":
		if op != 1 {
			return fmt.Errorf("fake Wayland: unexpected xdg-output manager opcode %d", op)
		}
		a := &wlArgs{b: args}
		newID := a.Uint()
		outID := a.Uint()
		spec := st.outputByObj[outID]
		if spec == nil {
			return fmt.Errorf("fake Wayland: xdg-output for unknown output %d", outID)
		}
		st.objects[newID] = "zxdg_output_v1"
		if err := send(newID, 0, (&wlMsg{}).Int(int32(spec.lx)).Int(int32(spec.ly))); err != nil {
			return err
		}
		if err := send(newID, 1, (&wlMsg{}).Int(int32(spec.lw)).Int(int32(spec.lh))); err != nil {
			return err
		}
		return send(newID, 2, nil)
	case "zwlr_screencopy_manager_v1":
		if op != 0 {
			return fmt.Errorf("fake Wayland: unexpected screencopy manager opcode %d", op)
		}
		a := &wlArgs{b: args}
		frameID := a.Uint()
		_ = a.Int() // overlay cursor
		outID := a.Uint()
		spec := st.outputByObj[outID]
		if spec == nil {
			return fmt.Errorf("fake Wayland: screencopy for unknown output %d", outID)
		}
		st.objects[frameID] = "zwlr_screencopy_frame_v1"
		st.frameOutput[frameID] = outID
		if err := send(frameID, 0, (&wlMsg{}).Uint(1).Uint(uint32(spec.capW)).Uint(uint32(spec.capH)).
			Uint(uint32(spec.capW*4))); err != nil {
			return err
		}
		return send(frameID, 1, (&wlMsg{}).Uint(0))
	case "zwlr_screencopy_frame_v1":
		switch op {
		case 0: // copy
			a := &wlArgs{b: args}
			bufID := a.Uint()
			buf, ok := st.buffers[bufID]
			if !ok {
				return fmt.Errorf("fake Wayland: copy to unknown buffer %d", bufID)
			}
			if err := fillFakeScreen(buf.fd, buf); err != nil {
				return err
			}
			return send(id, 2, nil)
		case 1: // destroy
			delete(st.objects, id)
			delete(st.frameOutput, id)
			return send(wlDisplayID, 1, (&wlMsg{}).Uint(id))
		default:
			return fmt.Errorf("fake Wayland: unexpected screencopy frame opcode %d", op)
		}
	case "wl_shm":
		if op != 0 {
			return fmt.Errorf("fake Wayland: unexpected wl_shm opcode %d", op)
		}
		a := &wlArgs{b: args}
		poolID := a.Uint()
		_ = a.Int()
		fd, err := sc.popFD()
		if err != nil {
			return err
		}
		st.objects[poolID] = "wl_shm_pool"
		st.poolFD[poolID] = fd
		s.keepFD(fd)
	case "wl_shm_pool":
		switch op {
		case 0: // create_buffer
			a := &wlArgs{b: args}
			bufID := a.Uint()
			offset := int(a.Int())
			w, h, stride := int(a.Int()), int(a.Int()), int(a.Int())
			format := a.Uint()
			fd, ok := st.poolFD[id]
			if !ok {
				return fmt.Errorf("fake Wayland: buffer from unknown pool %d", id)
			}
			st.objects[bufID] = "wl_buffer"
			st.buffers[bufID] = fakeWlBuffer{fd: fd, offset: offset, w: w, h: h, stride: stride, format: format}
		case 1: // destroy
			delete(st.objects, id)
			delete(st.poolFD, id)
		default:
			return fmt.Errorf("fake Wayland: unexpected wl_shm_pool opcode %d", op)
		}
	case "wl_buffer":
		if op != 0 {
			return fmt.Errorf("fake Wayland: unexpected wl_buffer opcode %d", op)
		}
		delete(st.objects, id)
		return send(wlDisplayID, 1, (&wlMsg{}).Uint(id))
	case "zwlr_virtual_pointer_manager_v1":
		if op != 0 {
			return fmt.Errorf("fake Wayland: unexpected virtual pointer manager opcode %d", op)
		}
		a := &wlArgs{b: args}
		_ = a.Uint()
		newID := a.Uint()
		st.objects[newID] = "zwlr_virtual_pointer_v1"
	case "zwlr_virtual_pointer_v1":
		if op > 8 {
			return fmt.Errorf("fake Wayland: unexpected virtual pointer opcode %d", op)
		}
	case "zwp_virtual_keyboard_manager_v1":
		if op != 0 {
			return fmt.Errorf("fake Wayland: unexpected virtual keyboard manager opcode %d", op)
		}
		a := &wlArgs{b: args}
		_ = a.Uint()
		newID := a.Uint()
		st.objects[newID] = "zwp_virtual_keyboard_v1"
	case "zwp_virtual_keyboard_v1":
		switch op {
		case 0: // keymap
			a := &wlArgs{b: args}
			_ = a.Uint()
			size := int(a.Uint())
			fd, err := sc.popFD()
			if err != nil {
				return err
			}
			data := make([]byte, size)
			got := 0
			for got < size {
				n, err := syscall.Pread(fd, data[got:], int64(got))
				if err != nil || n == 0 {
					syscall.Close(fd)
					if err == nil {
						err = fmt.Errorf("short keymap file")
					}
					return err
				}
				got += n
			}
			syscall.Close(fd)
			ok := strings.HasPrefix(string(data), "xkb_keymap")
			s.mu.Lock()
			s.keymapSizes = append(s.keymapSizes, size)
			s.keymapStartsOK = append(s.keymapStartsOK, ok)
			s.mu.Unlock()
		case 1: // key
		case 2: // modifiers
		default:
			return fmt.Errorf("fake Wayland: unexpected virtual keyboard opcode %d", op)
		}
	case "org_kde_kwin_fake_input":
		if op > 12 {
			return fmt.Errorf("fake Wayland: unexpected fake input opcode %d", op)
		}
	default:
		return fmt.Errorf("fake Wayland: request opcode %d on unexpected object %d (%s)", op, id, iface)
	}
	return nil
}

func fillFakeScreen(fd int, b fakeWlBuffer) error {
	data := make([]byte, b.stride*b.h)
	for y := 0; y < b.h; y++ {
		for x := 0; x < b.w; x++ {
			off := y*b.stride + x*4
			if x < b.w/2 {
				data[off+0], data[off+1], data[off+2], data[off+3] = 0, 0, 255, 255 // red
			} else {
				data[off+0], data[off+1], data[off+2], data[off+3] = 255, 0, 0, 255 // blue
			}
		}
	}
	off := int64(b.offset)
	for len(data) > 0 {
		n, err := syscall.Pwrite(fd, data, off)
		if err != nil {
			return err
		}
		if n <= 0 {
			return fmt.Errorf("fake Wayland: short shm write")
		}
		data = data[n:]
		off += int64(n)
	}
	return nil
}
