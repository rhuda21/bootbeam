package main

import (
	"fmt"
	"time"
)

// kdeBackend captures through xdg-desktop-portal's Screenshot interface and
// injects input through KWin's org_kde_kwin_fake_input protocol.
type kdeBackend struct {
	r    *wlRuntime
	fake uint32
}

func newKDEBackend(r *wlRuntime) (*kdeBackend, error) {
	if r.fakeInput == 0 {
		return nil, fmt.Errorf("KDE fake input is not available")
	}
	if r.kdeVersion < 4 {
		return nil, fmt.Errorf("KDE fake input protocol is too old")
	}
	b := &kdeBackend{r: r, fake: r.fakeInput}
	if err := r.conn.send(b.fake, 0, (&wlMsg{}).String("Bootbeam").String("Remote screen control")); err != nil {
		return nil, err
	}
	if err := r.conn.roundtrip(); err != nil {
		return nil, err
	}
	return b, nil
}

func (b *kdeBackend) hasInput() bool { return b.fake != 0 }

func (b *kdeBackend) Size() (int, int) {
	_, _, w, h, _ := desktopBounds(b.r.outputs)
	return w, h
}

func (b *kdeBackend) bounds() (minX, minY, totalW, totalH int) {
	minX, minY, totalW, totalH, _ = desktopBounds(b.r.outputs)
	return
}

func (b *kdeBackend) moveAbs(x, y int) error {
	minX, minY, totalW, totalH := b.bounds()
	if x < 0 {
		x = 0
	}
	if y < 0 {
		y = 0
	}
	if totalW > 0 && x >= totalW {
		x = totalW - 1
	}
	if totalH > 0 && y >= totalH {
		y = totalH - 1
	}
	return b.r.conn.send(b.fake, 9, (&wlMsg{}).Fixed(float64(minX+x)).Fixed(float64(minY+y)))
}

func (b *kdeBackend) Move(x, y int) error { return b.moveAbs(x, y) }

func (b *kdeBackend) key(code, state uint32) error {
	return b.r.conn.send(b.fake, 10, (&wlMsg{}).Uint(code).Uint(state))
}

func (b *kdeBackend) button(code, state uint32) error {
	return b.r.conn.send(b.fake, 2, (&wlMsg{}).Uint(code).Uint(state))
}

func (b *kdeBackend) Click(x, y int, button string) error {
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

func (b *kdeBackend) Wheel(x, y, amount int) error {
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
	return b.r.conn.send(b.fake, 3, (&wlMsg{}).Uint(0).Fixed(-15.0*float64(amount)))
}

func (b *kdeBackend) tap(k evdevKey) error {
	if k.shift {
		if err := b.key(42, 1); err != nil {
			return err
		}
	}
	if err := b.key(k.code, 1); err != nil {
		return err
	}
	if err := b.key(k.code, 0); err != nil {
		return err
	}
	if k.shift {
		return b.key(42, 0)
	}
	return nil
}

func (b *kdeBackend) Key(name string) error {
	k, err := keyNameEvdev(name)
	if err != nil {
		return err
	}
	return b.tap(k)
}

func (b *kdeBackend) Text(s string) error {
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

func (b *kdeBackend) Capture(maxW, quality int) ([]byte, int, int, error) {
	if err := b.r.ensurePortal(); err != nil {
		return nil, 0, 0, err
	}
	jpg, w, h, err := portalScreenshot(b.r.dbus, maxW, quality)
	if err != nil && b.r.dbus != nil && b.r.dbus.isDead() {
		// The session bus connection dropped; reconnect once and try again.
		b.r.dbus = nil
		b.r.dbusPortal = false
		if rerr := b.r.ensurePortal(); rerr == nil {
			return portalScreenshot(b.r.dbus, maxW, quality)
		}
	}
	return jpg, w, h, err
}

func (b *kdeBackend) Close() { b.r.Close() }
