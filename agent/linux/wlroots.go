package main

import (
	"fmt"
	"image"
	"io"
	"os"
	"sync"
	"time"
)

// wlrootsBackend uses wlr-screencopy for pictures and wlroots' virtual
// pointer/keyboard protocols for input. These are offered by Sway, Hyprland
// (where enabled), and other wlroots-based Wayland compositors.
type wlrootsBackend struct {
	r        *wlRuntime
	outputs  []*wlOutput
	pointer  uint32
	keyboard uint32
}

func newWlrootsBackend(r *wlRuntime) (*wlrootsBackend, error) {
	if len(r.outputs) == 0 {
		return nil, fmt.Errorf("Wayland compositor has no active outputs")
	}
	b := &wlrootsBackend{r: r, outputs: r.outputs}
	if r.vptrMgr != 0 && r.seat != 0 {
		id := r.conn.newID(nil)
		if err := r.conn.send(r.vptrMgr, 0, (&wlMsg{}).Uint(r.seat).Uint(id)); err != nil {
			return nil, err
		}
		b.pointer = id
	}
	if r.vkeyMgr != 0 && r.seat != 0 {
		id := r.conn.newID(nil)
		if err := r.conn.send(r.vkeyMgr, 0, (&wlMsg{}).Uint(r.seat).Uint(id)); err != nil {
			return nil, err
		}
		if err := sendWlKeymap(r.conn, id); err != nil {
			return nil, err
		}
		b.keyboard = id
	}
	if err := r.conn.roundtrip(); err != nil {
		return nil, err
	}
	return b, nil
}

func sendWlKeymap(c *wlConn, keyboard uint32) error {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	f, err := os.CreateTemp(dir, "bootbeam-keymap-*")
	if err != nil && dir != "" {
		f, err = os.CreateTemp("", "bootbeam-keymap-*")
	}
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err := f.Write(keymapXKB); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Seek(0, 0); err != nil {
		f.Close()
		return err
	}
	err = c.send(keyboard, 0, (&wlMsg{}).Uint(1).FD(int(f.Fd())).Uint(uint32(len(keymapXKB))))
	f.Close()
	return err
}

func (b *wlrootsBackend) hasInput() bool { return b.pointer != 0 || b.keyboard != 0 }

func (b *wlrootsBackend) Size() (int, int) {
	_, _, w, h, _ := desktopBounds(b.outputs)
	return w, h
}

func (b *wlrootsBackend) bounds() (minX, minY, totalW, totalH int) {
	minX, minY, totalW, totalH, _ = desktopBounds(b.outputs)
	return
}

func wlTime() uint32 { return uint32(time.Now().UnixMilli()) }

func (b *wlrootsBackend) moveAbs(x, y int) error {
	if b.pointer == 0 {
		return fmt.Errorf("Wayland compositor does not offer virtual pointer input")
	}
	_, _, totalW, totalH := b.bounds()
	if totalW < 1 {
		totalW = 1
	}
	if totalH < 1 {
		totalH = 1
	}
	if x < 0 {
		x = 0
	}
	if y < 0 {
		y = 0
	}
	if x >= totalW {
		x = totalW - 1
	}
	if y >= totalH {
		y = totalH - 1
	}
	c := b.r.conn
	if err := c.send(b.pointer, 1, (&wlMsg{}).Uint(wlTime()).Uint(uint32(x)).Uint(uint32(y)).
		Uint(uint32(totalW)).Uint(uint32(totalH))); err != nil {
		return err
	}
	return c.send(b.pointer, 4, nil)
}

func (b *wlrootsBackend) Move(x, y int) error { return b.moveAbs(x, y) }

func waylandButton(button string) uint32 {
	switch button {
	case "right":
		return 0x111 // BTN_RIGHT
	case "middle":
		return 0x112 // BTN_MIDDLE
	default:
		return 0x110 // BTN_LEFT
	}
}

func (b *wlrootsBackend) button(code, state uint32) error {
	c := b.r.conn
	if err := c.send(b.pointer, 2, (&wlMsg{}).Uint(wlTime()).Uint(code).Uint(state)); err != nil {
		return err
	}
	return c.send(b.pointer, 4, nil)
}

func (b *wlrootsBackend) Click(x, y int, button string) error {
	if err := b.moveAbs(x, y); err != nil {
		return err
	}
	code := waylandButton(button)
	if err := b.button(code, 1); err != nil {
		return err
	}
	time.Sleep(35 * time.Millisecond)
	return b.button(code, 0)
}

func (b *wlrootsBackend) Wheel(x, y, amount int) error {
	if err := b.moveAbs(x, y); err != nil {
		return err
	}
	if amount == 0 {
		amount = 1
	}
	if amount > 10 {
		amount = 10
	} else if amount < -10 {
		amount = -10
	}
	// Wayland's positive vertical axis is a scroll down; dashboard-positive
	// amounts mean scroll up.
	value := -15.0 * float64(amount)
	c := b.r.conn
	if err := c.send(b.pointer, 5, (&wlMsg{}).Uint(0)); err != nil { // axis_source: wheel
		return err
	}
	if err := c.send(b.pointer, 7, (&wlMsg{}).Uint(wlTime()).Uint(0).Fixed(value).Int(int32(-amount))); err != nil {
		return err
	}
	return c.send(b.pointer, 4, nil)
}

func (b *wlrootsBackend) sendKey(code, state uint32) error {
	return b.r.conn.send(b.keyboard, 1, (&wlMsg{}).Uint(wlTime()).Uint(code).Uint(state))
}

func (b *wlrootsBackend) tap(k evdevKey) error {
	if b.keyboard == 0 {
		return fmt.Errorf("Wayland compositor does not offer virtual keyboard input")
	}
	if k.shift {
		if err := b.sendKey(42, 1); err != nil { // KEY_LEFTSHIFT
			return err
		}
	}
	if err := b.sendKey(k.code, 1); err != nil {
		return err
	}
	if err := b.sendKey(k.code, 0); err != nil {
		return err
	}
	if k.shift {
		return b.sendKey(42, 0)
	}
	return nil
}

func (b *wlrootsBackend) Key(name string) error {
	k, err := keyNameEvdev(name)
	if err != nil {
		return err
	}
	return b.tap(k)
}

func (b *wlrootsBackend) Text(s string) error {
	for _, r := range s {
		k, ok := evdevForRune(r)
		if !ok {
			continue
		}
		if err := b.tap(k); err != nil {
			return err
		}
	}
	return nil
}

func (b *wlrootsBackend) Close() { b.r.Close() }

type screencopyFrame struct {
	bufCh  chan struct{}
	doneCh chan struct{}
	bufOne sync.Once
	done   sync.Once

	format, w, h, stride int
	yInvert              bool
	err                  error
}

func (f *screencopyFrame) closeBuf()  { f.bufOne.Do(func() { close(f.bufCh) }) }
func (f *screencopyFrame) closeDone() { f.done.Do(func() { close(f.doneCh) }) }

type rawCapture struct {
	raw    []byte
	w, h   int
	stride int
	format uint32
	yInv   bool
}

func (r *wlRuntime) captureOutput(outID uint32) (*rawCapture, error) {
	if r.screencopy == 0 || r.shm == 0 {
		return nil, fmt.Errorf("no Wayland screencopy support")
	}
	st := &screencopyFrame{bufCh: make(chan struct{}), doneCh: make(chan struct{})}
	frameID := r.conn.newID(func(op uint16, a *wlArgs) {
		switch op {
		case 0: // buffer
			st.format = int(a.Uint())
			st.w, st.h = int(a.Uint()), int(a.Uint())
			st.stride = int(a.Uint())
			st.closeBuf()
		case 1: // flags
			if a.Uint()&1 != 0 {
				st.yInvert = true
			}
		case 2: // ready
			st.closeDone()
		case 3: // failed
			st.err = fmt.Errorf("Wayland screencopy failed")
			st.closeDone()
		}
	})
	if err := r.conn.send(r.screencopy, 0, (&wlMsg{}).Uint(frameID).Int(0).Uint(outID)); err != nil {
		r.conn.mu.Lock()
		delete(r.conn.handlers, frameID)
		r.conn.mu.Unlock()
		return nil, err
	}
	destroyFrame := func() {
		_ = r.conn.send(frameID, 1, nil)
	}
	timer := time.NewTimer(5 * time.Second)
	select {
	case <-st.bufCh:
		timer.Stop()
	case <-st.doneCh:
		timer.Stop()
		if st.err != nil {
			return nil, st.err
		}
		return nil, fmt.Errorf("Wayland screencopy ended without a buffer")
	case <-r.conn.done:
		timer.Stop()
		return nil, fmt.Errorf("Wayland connection closed during screencopy")
	case <-timer.C:
		destroyFrame()
		return nil, fmt.Errorf("Wayland screencopy timed out")
	}
	select {
	case <-st.doneCh:
		// The capture failed right after announcing its buffer.
		if st.err != nil {
			return nil, st.err
		}
		return nil, fmt.Errorf("Wayland screencopy ended before the copy")
	default:
	}
	if st.w <= 0 || st.h <= 0 || st.stride < st.w*4 || st.w > 16384 || st.h > 16384 || st.stride > 65536 {
		destroyFrame()
		return nil, fmt.Errorf("Wayland screencopy offered a bad buffer %dx%d stride %d", st.w, st.h, st.stride)
	}
	size64 := int64(st.stride) * int64(st.h)
	if size64 <= 0 || size64 > 1<<30 {
		destroyFrame()
		return nil, fmt.Errorf("Wayland screencopy offered a buffer that is too large")
	}
	size := int(size64)
	file, err := createShmFile(size)
	if err != nil {
		destroyFrame()
		return nil, err
	}
	defer file.Close()
	poolID := r.conn.newID(nil)
	if err := r.conn.send(r.shm, 0, (&wlMsg{}).Uint(poolID).FD(int(file.Fd())).Int(int32(size))); err != nil {
		destroyFrame()
		return nil, err
	}
	bufID := r.conn.newID(nil)
	if err := r.conn.send(poolID, 0, (&wlMsg{}).Uint(bufID).Int(0).
		Int(int32(st.w)).Int(int32(st.h)).Int(int32(st.stride)).Uint(uint32(st.format))); err != nil {
		destroyFrame()
		return nil, err
	}
	_ = r.conn.send(poolID, 1, nil) // pool can be destroyed once buffers exist
	if err := r.conn.send(frameID, 0, (&wlMsg{}).Uint(bufID)); err != nil {
		_ = r.conn.send(bufID, 0, nil)
		destroyFrame()
		return nil, err
	}
	timer = time.NewTimer(5 * time.Second)
	select {
	case <-st.doneCh:
		timer.Stop()
	case <-r.conn.done:
		timer.Stop()
		return nil, fmt.Errorf("Wayland connection closed during screencopy")
	case <-timer.C:
		_ = r.conn.send(bufID, 0, nil)
		destroyFrame()
		return nil, fmt.Errorf("Wayland screencopy copy timed out")
	}
	_ = r.conn.send(bufID, 0, nil)
	destroyFrame()
	if st.err != nil {
		return nil, st.err
	}
	if _, err := file.Seek(0, 0); err != nil {
		return nil, err
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(file, data); err != nil {
		return nil, err
	}
	return &rawCapture{raw: data, w: st.w, h: st.h, stride: st.stride, format: uint32(st.format), yInv: st.yInvert}, nil
}

func createShmFile(size int) (*os.File, error) {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir != "" {
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			if f, err := os.CreateTemp(dir, "bootbeam-wlshm-*"); err == nil {
				return prepShmFile(f, size)
			}
		}
	}
	f, err := os.CreateTemp("", "bootbeam-wlshm-*")
	if err != nil {
		return nil, err
	}
	return prepShmFile(f, size)
}

func prepShmFile(f *os.File, size int) (*os.File, error) {
	name := f.Name()
	// Unlink immediately: the descriptor keeps the shared memory alive and
	// nothing is left behind if the helper stops.
	_ = os.Remove(name)
	if err := f.Truncate(int64(size)); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func wlShmPix(format uint32) (func([]byte) (byte, byte, byte), error) {
	switch format {
	case 0, 1: // ARGB8888, XRGB8888: bytes B, G, R, A/X
		return func(p []byte) (byte, byte, byte) { return p[2], p[1], p[0] }, nil
	case 0x34324258, 0x34324241: // XBGR8888, ABGR8888: bytes R, G, B, A/X
		return func(p []byte) (byte, byte, byte) { return p[0], p[1], p[2] }, nil
	}
	return nil, fmt.Errorf("unsupported Wayland screen buffer format 0x%x", format)
}

type capturedOutput struct {
	rect outputRect
	cap  *rawCapture
}

// compositeWayland scales each captured output into its place in the logical
// desktop and encodes the result as one JPEG.
func compositeWayland(outs []capturedOutput, minX, minY, totalW, totalH, maxW, quality int) ([]byte, int, int, error) {
	if totalW <= 0 || totalH <= 0 || totalW > 65536 || totalH > 65536 ||
		int64(totalW)*int64(totalH) > 64<<20 {
		return nil, 0, 0, fmt.Errorf("Wayland desktop size %dx%d is not supported", totalW, totalH)
	}
	dw, dh := scaledSize(totalW, totalH, maxW)
	if int64(dw)*int64(dh) > 16<<20 {
		return nil, 0, 0, fmt.Errorf("Wayland output picture %dx%d is too large", dw, dh)
	}
	img := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for _, o := range outs {
		pix, err := wlShmPix(o.cap.format)
		if err != nil {
			return nil, 0, 0, err
		}
		r := o.rect
		rx0 := r.x - minX
		ry0 := r.y - minY
		dx0 := rx0 * dw / totalW
		dx1 := (rx0 + r.w) * dw / totalW
		dy0 := ry0 * dh / totalH
		dy1 := (ry0 + r.h) * dh / totalH
		if dx0 < 0 {
			dx0 = 0
		}
		if dy0 < 0 {
			dy0 = 0
		}
		if dx1 > dw {
			dx1 = dw
		}
		if dy1 > dh {
			dy1 = dh
		}
		if dx1 <= dx0 {
			if dx0 >= dw {
				continue
			}
			dx1 = dx0 + 1
		}
		if dy1 <= dy0 {
			if dy0 >= dh {
				continue
			}
			dy1 = dy0 + 1
		}
		cw, ch := dx1-dx0, dy1-dy0
		for y := dy0; y < dy1; y++ {
			sy := (y - dy0) * o.cap.h / ch
			if o.cap.yInv {
				sy = o.cap.h - 1 - sy
			}
			if sy < 0 {
				sy = 0
			}
			if sy >= o.cap.h {
				sy = o.cap.h - 1
			}
			if o.cap.w <= 0 || o.cap.h <= 0 || o.cap.stride < o.cap.w*4 ||
				sy*o.cap.stride > len(o.cap.raw) {
				continue
			}
			row := o.cap.raw[sy*o.cap.stride:]
			di := y*img.Stride + dx0*4
			for x := dx0; x < dx1; x++ {
				sx := (x - dx0) * o.cap.w / cw
				if sx >= o.cap.w {
					sx = o.cap.w - 1
				}
				off := sx * 4
				if off+4 > len(row) {
					break
				}
				red, green, blue := pix(row[off : off+4])
				img.Pix[di] = red
				img.Pix[di+1] = green
				img.Pix[di+2] = blue
				img.Pix[di+3] = 255
				di += 4
			}
		}
	}
	return encodeJPEG(img, quality)
}

func (b *wlrootsBackend) Capture(maxW, quality int) ([]byte, int, int, error) {
	minX, minY, totalW, totalH, rects := desktopBounds(b.outputs)
	if totalW <= 0 || totalH <= 0 || len(rects) == 0 {
		return nil, 0, 0, fmt.Errorf("Wayland compositor reports no screen size")
	}
	var captured []capturedOutput
	for _, rect := range rects {
		c, err := b.captureOne(rect)
		if err != nil {
			return nil, 0, 0, err
		}
		captured = append(captured, capturedOutput{rect: rect, cap: c})
	}
	jpg, _, _, err := compositeWayland(captured, minX, minY, totalW, totalH, maxW, quality)
	if err != nil {
		return nil, 0, 0, err
	}
	return jpg, totalW, totalH, nil
}

func (b *wlrootsBackend) captureOne(rect outputRect) (*rawCapture, error) {
	// wl_output resources may have been re-created; find the current resource
	// by id from the output list.
	for _, o := range b.outputs {
		if o.id == rect.id {
			return b.r.captureOutput(o.id)
		}
	}
	return nil, fmt.Errorf("Wayland output %d disappeared", rect.id)
}
