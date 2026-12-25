package main

import (
	_ "embed"
	"fmt"
	"strings"
)

// keymapXKB is a US XKB keymap compiled from xkbcomp's output. The wlroots
// virtual-keyboard protocol asks the client to supply a keymap before sending
// keys; embedding it keeps the helper a single file with no xkb tools needed
// in the live system.
//
//go:embed keymap.xkb
var keymapXKB []byte

type evdevKey struct {
	code  uint32
	shift bool
}

var asciiEvdev = func() map[rune]evdevKey {
	m := map[rune]evdevKey{}
	addRow := func(lower string, first uint32) {
		for i, r := range lower {
			code := first + uint32(i)
			m[r] = evdevKey{code: code}
			m[r-'a'+'A'] = evdevKey{code: code, shift: true}
		}
	}
	addRow("qwertyuiop", 16)
	addRow("asdfghjkl", 30)
	addRow("zxcvbnm", 44)
	for i, r := range "1234567890" {
		m[r] = evdevKey{code: uint32(2 + i)}
	}
	for i, r := range "!@#$%^&*()" {
		m[r] = evdevKey{code: uint32(2 + i), shift: true}
	}
	for _, p := range []struct {
		r     rune
		code  uint32
		shift bool
	}{
		{'`', 41, false}, {'~', 41, true},
		{'-', 12, false}, {'_', 12, true},
		{'=', 13, false}, {'+', 13, true},
		{'[', 26, false}, {'{', 26, true},
		{']', 27, false}, {'}', 27, true},
		{'\\', 43, false}, {'|', 43, true},
		{';', 39, false}, {':', 39, true},
		{'\'', 40, false}, {'"', 40, true},
		{',', 51, false}, {'<', 51, true},
		{'.', 52, false}, {'>', 52, true},
		{'/', 53, false}, {'?', 53, true},
		{' ', 57, false},
		{'\n', 28, false}, {'\r', 28, false}, {'\t', 15, false},
	} {
		m[p.r] = evdevKey{code: p.code, shift: p.shift}
	}
	return m
}()

var keysymEvdev = map[uint32]evdevKey{
	0xff0d: {28, false},  // Return
	0xff09: {15, false},  // Tab
	0xff1b: {1, false},   // Escape
	0xff08: {14, false},  // BackSpace
	0xffff: {111, false}, // Delete
	0xff63: {110, false}, // Insert
	0xff52: {103, false}, // Up
	0xff54: {108, false}, // Down
	0xff51: {105, false}, // Left
	0xff53: {106, false}, // Right
	0xff50: {102, false}, // Home
	0xff57: {107, false}, // End
	0xff55: {104, false}, // Prior / Page Up
	0xff56: {109, false}, // Next / Page Down
	0x20:   {57, false},  // space
	0xffe1: {42, false},  // Shift_L
	0xffe3: {29, false},  // Control_L
	0xffe9: {56, false},  // Alt_L
	0xffeb: {125, false}, // Super_L
	0xffbe: {59, false},  // F1
	0xffbf: {60, false},
	0xffc0: {61, false},
	0xffc1: {62, false},
	0xffc2: {63, false},
	0xffc3: {64, false},
	0xffc4: {65, false},
	0xffc5: {66, false},
	0xffc6: {67, false},
	0xffc7: {68, false},
	0xffc8: {87, false}, // F11
	0xffc9: {88, false}, // F12
}

// evdevForKeysym maps an X11 keysym to a Linux evdev key code and whether
// Shift must be held for the US layout in keymapXKB.
func evdevForKeysym(ks uint32) (evdevKey, bool) {
	if k, ok := keysymEvdev[ks]; ok {
		return k, true
	}
	if ks < 0x80 {
		k, ok := asciiEvdev[rune(ks)]
		return k, ok
	}
	return evdevKey{}, false
}

func evdevForRune(r rune) (evdevKey, bool) {
	k, ok := asciiEvdev[r]
	return k, ok
}

func keyNameEvdev(name string) (evdevKey, error) {
	ks, ok := keySyms[strings.ToLower(strings.TrimSpace(name))]
	if !ok {
		return evdevKey{}, fmt.Errorf("unknown key %q", name)
	}
	k, ok := evdevForKeysym(ks)
	if !ok {
		return evdevKey{}, fmt.Errorf("unknown key %q", name)
	}
	return k, nil
}
