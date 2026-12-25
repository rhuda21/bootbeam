package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// Input for Wayland desktops that give programs no input interface (KDE Plasma
// 6 hides its fake-input protocol, and GNOME needs its own remote-desktop
// service). The helper runs as root in a live system, so it can create a
// virtual keyboard and a virtual absolute pointer with /dev/uinput. The
// compositor treats them like any other attached hardware, exactly as a
// virtual machine's tablet does.

const (
	evSyn = 0
	evKey = 1
	evRel = 2
	evAbs = 3

	absX      = 0
	absY      = 1
	relWheel  = 8
	relHWheel = 6
	absRange  = 65535

	uiDevCreate = 0x5501
	uiSetEvBit  = 0x40045564
	uiSetKeyBit = 0x40045565
	uiSetRelBit = 0x40045566
	uiSetAbsBit = 0x40045567
)

type uinputDev struct {
	f *os.File
}

var (
	uiMu    sync.Mutex
	uiKbd   *uinputDev
	uiMouse *uinputDev
)

func uiIoctl(f *os.File, req uintptr, arg uintptr) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), req, arg); e != 0 {
		return e
	}
	return nil
}

func openUinput() (*os.File, error) {
	for try := 0; try < 2; try++ {
		for _, p := range []string{"/dev/uinput", "/dev/input/uinput"} {
			if f, err := os.OpenFile(p, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
				return f, nil
			}
		}
		if try == 0 {
			if t, err := exec.LookPath("modprobe"); err == nil {
				exec.Command(t, "uinput").Run()
				time.Sleep(300 * time.Millisecond)
			}
		}
	}
	return nil, fmt.Errorf("cannot open /dev/uinput (the live system has no uinput driver)")
}

func newUinputDev(name string, keys []int, rels []int, abs bool) (*uinputDev, error) {
	f, err := openUinput()
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*uinputDev, error) { f.Close(); return nil, err }
	if err := uiIoctl(f, uiSetEvBit, evKey); err != nil {
		return fail(err)
	}
	for _, k := range keys {
		if err := uiIoctl(f, uiSetKeyBit, uintptr(k)); err != nil {
			return fail(err)
		}
	}
	if len(rels) > 0 {
		if err := uiIoctl(f, uiSetEvBit, evRel); err != nil {
			return fail(err)
		}
		for _, r := range rels {
			if err := uiIoctl(f, uiSetRelBit, uintptr(r)); err != nil {
				return fail(err)
			}
		}
	}
	if abs {
		if err := uiIoctl(f, uiSetEvBit, evAbs); err != nil {
			return fail(err)
		}
		for _, a := range []int{absX, absY} {
			if err := uiIoctl(f, uiSetAbsBit, uintptr(a)); err != nil {
				return fail(err)
			}
		}
	}
	// struct uinput_user_dev: name[80], input_id (4 x u16), ff_effects_max,
	// then absmax/absmin/absfuzz/absflat of 64 int32 each.
	dev := make([]byte, 80+8+4+4*64*4)
	copy(dev, name)
	binary.LittleEndian.PutUint16(dev[80:], 3) // BUS_USB
	binary.LittleEndian.PutUint16(dev[82:], 0x1209)
	binary.LittleEndian.PutUint16(dev[84:], 0xb007)
	binary.LittleEndian.PutUint16(dev[86:], 1)
	if abs {
		base := 80 + 8 + 4
		for _, a := range []int{absX, absY} {
			binary.LittleEndian.PutUint32(dev[base+a*4:], absRange) // absmax
		}
	}
	if _, err := f.Write(dev); err != nil {
		return fail(err)
	}
	if err := uiIoctl(f, uiDevCreate, 0); err != nil {
		return fail(err)
	}
	time.Sleep(400 * time.Millisecond) // let the compositor notice the new device
	return &uinputDev{f: f}, nil
}

func (d *uinputDev) emit(typ, code uint16, val int32) error {
	b := make([]byte, 24)
	binary.LittleEndian.PutUint16(b[16:], typ)
	binary.LittleEndian.PutUint16(b[18:], code)
	binary.LittleEndian.PutUint32(b[20:], uint32(val))
	_, err := d.f.Write(b)
	return err
}

func (d *uinputDev) sync() error { return d.emit(evSyn, 0, 0) }

func uinputDevices() (*uinputDev, *uinputDev, error) {
	if uiKbd != nil && uiMouse != nil {
		return uiKbd, uiMouse, nil
	}
	var keys []int
	for k := 1; k < 249; k++ {
		keys = append(keys, k)
	}
	kbd, err := newUinputDev("Bootbeam virtual keyboard", keys, nil, false)
	if err != nil {
		return nil, nil, err
	}
	mouse, err := newUinputDev("Bootbeam virtual tablet", []int{0x110, 0x111, 0x112}, []int{relWheel, relHWheel}, true)
	if err != nil {
		kbd.f.Close()
		return nil, nil, err
	}
	uiKbd, uiMouse = kbd, mouse
	return kbd, mouse, nil
}

func (d *uinputDev) tap(code uint32, shift bool) error {
	if shift {
		d.emit(evKey, 42, 1)
	}
	d.emit(evKey, uint16(code), 1)
	d.sync()
	time.Sleep(8 * time.Millisecond)
	d.emit(evKey, uint16(code), 0)
	if shift {
		d.emit(evKey, 42, 0)
	}
	return d.sync()
}

func (d *uinputDev) moveTo(x, y, w, h int) error {
	if w < 2 {
		w = 2
	}
	if h < 2 {
		h = 2
	}
	if x < 0 {
		x = 0
	}
	if y < 0 {
		y = 0
	}
	if x > w-1 {
		x = w - 1
	}
	if y > h-1 {
		y = h - 1
	}
	d.emit(evAbs, absX, int32(x*absRange/(w-1)))
	d.emit(evAbs, absY, int32(y*absRange/(h-1)))
	return d.sync()
}

// uinputInput carries out one dashboard command through the virtual devices.
// w and h are the screen size the dashboard works in.
func uinputInput(c command, w, h int) error {
	uiMu.Lock()
	defer uiMu.Unlock()
	kbd, mouse, err := uinputDevices()
	if err != nil {
		return err
	}
	switch c.Type {
	case "move":
		return mouse.moveTo(c.X, c.Y, w, h)
	case "click":
		if err := mouse.moveTo(c.X, c.Y, w, h); err != nil {
			return err
		}
		code := uint16(waylandButton(c.Button))
		time.Sleep(20 * time.Millisecond)
		mouse.emit(evKey, code, 1)
		mouse.sync()
		time.Sleep(40 * time.Millisecond)
		mouse.emit(evKey, code, 0)
		return mouse.sync()
	case "wheel":
		if err := mouse.moveTo(c.X, c.Y, w, h); err != nil {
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
		mouse.emit(evRel, relWheel, int32(-n)) // the dashboard's positive amount scrolls down
		return mouse.sync()
	case "key":
		k, err := keyNameEvdev(c.Key)
		if err != nil {
			return err
		}
		return kbd.tap(k.code, k.shift)
	case "text":
		for _, r := range c.Text {
			k, ok := evdevForRune(r)
			if !ok {
				continue
			}
			if err := kbd.tap(k.code, k.shift); err != nil {
				return err
			}
		}
		return nil
	}
	return fmt.Errorf("unknown command %q", c.Type)
}
