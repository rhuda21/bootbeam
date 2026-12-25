// Minimal Wayland client for the Linux helper: the wire protocol, global
// registry, output metadata and object plumbing, without libwayland or cgo.
// The helper speaks directly to the compositor's screen-capture and virtual
// pointer/keyboard protocols.
package main

import (
	"encoding/binary"
	"fmt"
	"math"
	"net"
	"sync"
	"syscall"
	"time"
)

const wlDisplayID = 1

type wlHandler func(op uint16, a *wlArgs)

type wlConn struct {
	c *net.UnixConn

	wmu sync.Mutex

	mu       sync.Mutex
	nextID   uint32
	handlers map[uint32]wlHandler
	err      error

	done      chan struct{}
	closeOnce sync.Once
}

type wlArgs struct {
	b []byte
}

func (a *wlArgs) Uint() uint32 {
	if len(a.b) < 4 {
		a.b = nil
		return 0
	}
	v := binary.LittleEndian.Uint32(a.b)
	a.b = a.b[4:]
	return v
}

func (a *wlArgs) Int() int32 { return int32(a.Uint()) }

func (a *wlArgs) Fixed() float64 { return float64(a.Int()) / 256 }

func (a *wlArgs) String() string {
	n := int(a.Uint())
	if n == 0 {
		return ""
	}
	if n < 0 {
		a.b = nil
		return ""
	}
	padded := (n + 3) &^ 3
	if len(a.b) < padded {
		a.b = nil
		return ""
	}
	s := string(a.b[:n-1])
	a.b = a.b[padded:]
	return s
}

func (a *wlArgs) FD() int {
	// Descriptors arrive out of band. None of the protocols used here expect
	// incoming descriptors, so this exists only for completeness.
	return -1
}

type wlMsg struct {
	b   []byte
	fds []int
}

func (m *wlMsg) Uint(v uint32) *wlMsg {
	m.b = binary.LittleEndian.AppendUint32(m.b, v)
	return m
}

func (m *wlMsg) Int(v int32) *wlMsg { return m.Uint(uint32(v)) }

func (m *wlMsg) Fixed(v float64) *wlMsg {
	return m.Int(int32(math.Round(v * 256)))
}

func (m *wlMsg) String(s string) *wlMsg {
	m.Uint(uint32(len(s) + 1))
	m.b = append(m.b, s...)
	m.b = append(m.b, 0)
	for len(m.b)%4 != 0 {
		m.b = append(m.b, 0)
	}
	return m
}

// FD attaches a file descriptor. Wayland sends descriptors out of band with
// SCM_RIGHTS; they take no space in the message body.
func (m *wlMsg) FD(fd int) *wlMsg {
	m.fds = append(m.fds, fd)
	return m
}

func dialWayland(path string) (*wlConn, error) {
	uc, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	c := &wlConn{
		c:        uc,
		nextID:   2,
		handlers: map[uint32]wlHandler{},
		done:     make(chan struct{}),
	}
	c.handlers[wlDisplayID] = func(op uint16, a *wlArgs) {
		switch op {
		case 0: // error
			obj, code, msg := a.Uint(), a.Uint(), a.String()
			c.fail(fmt.Errorf("Wayland error on object %d (code %d): %s", obj, code, msg))
		case 1: // delete_id
			id := a.Uint()
			c.mu.Lock()
			delete(c.handlers, id)
			c.mu.Unlock()
		}
	}
	go c.readLoop()
	return c, nil
}

func (c *wlConn) fail(err error) {
	c.mu.Lock()
	if c.err == nil {
		c.err = err
	}
	c.mu.Unlock()
	c.c.Close()
}

func (c *wlConn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *wlConn) Close() {
	c.closeOnce.Do(func() {
		c.fail(fmt.Errorf("Wayland connection closed"))
		<-c.done
	})
}

func (c *wlConn) newID(h wlHandler) uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := c.nextID
	c.nextID++
	if h != nil {
		c.handlers[id] = h
	}
	return id
}

func (c *wlConn) setHandler(id uint32, h wlHandler) {
	c.mu.Lock()
	c.handlers[id] = h
	c.mu.Unlock()
}

func (c *wlConn) send(id uint32, op uint16, m *wlMsg) error {
	if m == nil {
		m = &wlMsg{}
	}
	hdr := make([]byte, 8, 8+len(m.b))
	binary.LittleEndian.PutUint32(hdr, id)
	binary.LittleEndian.PutUint32(hdr[4:], uint32(8+len(m.b))<<16|uint32(op))
	b := append(hdr, m.b...)

	var oob []byte
	if len(m.fds) > 0 {
		oob = syscall.UnixRights(m.fds...)
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	n, _, err := c.c.WriteMsgUnix(b, oob, nil)
	if err != nil {
		return err
	}
	if n < len(b) {
		_, err = c.c.Write(b[n:])
	}
	return err
}

func (c *wlConn) readLoop() {
	defer close(c.done)
	var buf []byte
	rb := make([]byte, 64<<10)
	oob := make([]byte, syscall.CmsgSpace(4*28))
	for {
		n, oobn, _, _, err := c.c.ReadMsgUnix(rb, oob)
		if err != nil {
			if c.Err() == nil {
				c.fail(fmt.Errorf("Wayland read: %w", err))
			}
			return
		}
		if oobn > 0 {
			// No supported protocol sends descriptors to the helper. Close
			// any that arrive so they cannot leak.
			if cms, err := syscall.ParseSocketControlMessage(oob[:oobn]); err == nil {
				for i := range cms {
					if fds, err := syscall.ParseUnixRights(&cms[i]); err == nil {
						for _, fd := range fds {
							syscall.Close(fd)
						}
					}
				}
			}
		}
		buf = append(buf, rb[:n]...)
		for len(buf) >= 8 {
			id := binary.LittleEndian.Uint32(buf)
			so := binary.LittleEndian.Uint32(buf[4:])
			size, op := int(so>>16), uint16(so)
			if size < 8 {
				c.fail(fmt.Errorf("Wayland: bad message size %d", size))
				return
			}
			if len(buf) < size {
				break
			}
			c.mu.Lock()
			h := c.handlers[id]
			c.mu.Unlock()
			if h != nil {
				h(op, &wlArgs{b: buf[8:size]})
			}
			buf = buf[size:]
		}
		// Do not keep the whole old backing array alive.
		if len(buf) == 0 {
			buf = nil
		} else {
			buf = append([]byte(nil), buf...)
		}
	}
}

func (c *wlConn) roundtrip() error {
	done := make(chan struct{})
	var once sync.Once
	var id uint32
	id = c.newID(func(op uint16, a *wlArgs) {
		if op == 0 { // done
			c.mu.Lock()
			delete(c.handlers, id)
			c.mu.Unlock()
			once.Do(func() { close(done) })
		}
	})
	if err := c.send(wlDisplayID, 0, (&wlMsg{}).Uint(id)); err != nil {
		c.mu.Lock()
		delete(c.handlers, id)
		c.mu.Unlock()
		return err
	}
	drop := func() {
		c.mu.Lock()
		delete(c.handlers, id)
		c.mu.Unlock()
	}
	select {
	case <-done:
		return nil
	case <-c.done:
		drop()
		if err := c.Err(); err != nil {
			return err
		}
		return fmt.Errorf("Wayland connection closed")
	case <-time.After(5 * time.Second):
		drop()
		return fmt.Errorf("Wayland roundtrip timed out")
	}
}

type wlGlobal struct {
	Name    uint32
	Iface   string
	Version uint32
}

func (c *wlConn) globals() (uint32, []wlGlobal, error) {
	var mu sync.Mutex
	var globals []wlGlobal
	registry := c.newID(func(op uint16, a *wlArgs) {
		switch op {
		case 0: // global
			g := wlGlobal{Name: a.Uint(), Iface: a.String(), Version: a.Uint()}
			mu.Lock()
			globals = append(globals, g)
			mu.Unlock()
		}
	})
	if err := c.send(wlDisplayID, 1, (&wlMsg{}).Uint(registry)); err != nil {
		return 0, nil, err
	}
	if err := c.roundtrip(); err != nil {
		return 0, nil, err
	}
	mu.Lock()
	defer mu.Unlock()
	return registry, append([]wlGlobal(nil), globals...), nil
}

func (c *wlConn) bind(registry uint32, g wlGlobal, maxVersion uint32, h wlHandler) (id, version uint32, err error) {
	version = g.Version
	if maxVersion > 0 && version > maxVersion {
		version = maxVersion
	}
	if version < 1 {
		version = 1
	}
	id = c.newID(h)
	err = c.send(registry, 0, (&wlMsg{}).Uint(g.Name).String(g.Iface).Uint(version).Uint(id))
	return id, version, err
}

// wlOutput is the small part of wl_output the helper needs: its logical
// position and mode, used both for capture composition and for mapping the
// dashboard's logical coordinate space to compositor coordinates.
type wlOutput struct {
	id        uint32
	x, y      int
	w, h      int
	scale     int
	transform int
	hasMode   bool

	lx, ly, lw, lh int
	hasLogical     bool
	mu             sync.Mutex
}

func (c *wlConn) bindOutput(registry uint32, g wlGlobal, out *wlOutput) error {
	out.scale = 1
	id, _, err := c.bind(registry, g, 4, func(op uint16, a *wlArgs) {
		out.mu.Lock()
		defer out.mu.Unlock()
		switch op {
		case 0: // geometry
			out.x, out.y = int(a.Int()), int(a.Int())
			_, _ = a.Int(), a.Int() // physical size
			_ = a.Int()             // subpixel
			_ = a.String()          // make
			_ = a.String()          // model
			out.transform = int(a.Int())
		case 1: // mode
			flags, w, h := a.Uint(), int(a.Int()), int(a.Int())
			_ = a.Int()       // refresh
			if flags&1 != 0 { // current
				out.w, out.h, out.hasMode = w, h, true
			}
		case 3: // scale
			if s := int(a.Int()); s > 0 {
				out.scale = s
			}
		}
	})
	if err != nil {
		return err
	}
	out.id = id
	return nil
}

// bindXdgOutput requests xdg-output metadata (logical position and size). The
// manager is bound at version 2 so xdg_output.done is still sent.
func (c *wlConn) bindXdgOutput(xdgMgr uint32, out *wlOutput) error {
	id := c.newID(func(op uint16, a *wlArgs) {
		out.mu.Lock()
		defer out.mu.Unlock()
		switch op {
		case 0: // logical_position
			out.lx, out.ly = int(a.Int()), int(a.Int())
		case 1: // logical_size
			out.lw, out.lh = int(a.Int()), int(a.Int())
			if out.lw > 0 && out.lh > 0 {
				out.hasLogical = true
			}
		}
	})
	return c.send(xdgMgr, 1, (&wlMsg{}).Uint(id).Uint(out.id))
}

type outputRect struct {
	id         uint32
	x, y, w, h int
	scale      int
	transform  int
}

// logicalRect returns the output's layout rectangle in logical compositor
// coordinates and its capture size.
func (o *wlOutput) logicalRect() outputRect {
	o.mu.Lock()
	defer o.mu.Unlock()
	r := outputRect{id: o.id, scale: o.scale, transform: o.transform}
	if o.hasLogical && o.lw > 0 && o.lh > 0 {
		r.x, r.y, r.w, r.h = o.lx, o.ly, o.lw, o.lh
		return r
	}
	w, h := o.w, o.h
	if o.transform%2 == 1 {
		w, h = h, w
	}
	scale := o.scale
	if scale < 1 {
		scale = 1
	}
	w /= scale
	h /= scale
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}
	r.x, r.y, r.w, r.h = o.x, o.y, w, h
	return r
}

// desktopBounds returns the bounding box of all outputs in logical
// coordinates.
func desktopBounds(outs []*wlOutput) (minX, minY, totalW, totalH int, rects []outputRect) {
	first := true
	for _, o := range outs {
		r := o.logicalRect()
		if r.w <= 0 || r.h <= 0 {
			continue
		}
		rects = append(rects, r)
		if first {
			minX, minY = r.x, r.y
			maxX, maxY := r.x+r.w, r.y+r.h
			totalW, totalH = maxX-minX, maxY-minY
			first = false
			continue
		}
		if r.x < minX {
			minX = r.x
		}
		if r.y < minY {
			minY = r.y
		}
		if r.x+r.w > minX+totalW {
			totalW = r.x + r.w - minX
		}
		if r.y+r.h > minY+totalH {
			totalH = r.y + r.h - minY
		}
	}
	// Recompute the bounding box cleanly after minX/minY moved.
	if len(rects) > 0 {
		maxX, maxY := rects[0].x+rects[0].w, rects[0].y+rects[0].h
		minX, minY = rects[0].x, rects[0].y
		for _, r := range rects[1:] {
			if r.x < minX {
				minX = r.x
			}
			if r.y < minY {
				minY = r.y
			}
			if r.x+r.w > maxX {
				maxX = r.x + r.w
			}
			if r.y+r.h > maxY {
				maxY = r.y + r.h
			}
		}
		totalW, totalH = maxX-minX, maxY-minY
	}
	return
}
