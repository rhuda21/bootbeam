package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf16"
)

// A small editor for Windows registry hive files (Windows 2000 and newer). It
// works on the whole file in memory. Bootbeam uses it to prepare an installed
// Windows for another computer's network card, see nicprep.go.

const (
	regSZ       = 1
	regExpandSZ = 2
	regBinary   = 3
	regDWORD    = 4
	regMultiSZ  = 7
	regNone     = 0xffffffff
	regBinBase  = 0x1000
	regListMax  = 500 // keys in one subkey list before it is split
	regDataMax  = 16344
)

// regKey is the position of a key's cell; zero is never a key.
type regKey uint32

type regVal struct {
	name string
	typ  uint32
	data []byte
}

type regFree struct{ off, size uint32 }

type regHive struct {
	b    []byte // the file, up to the end of the last bin
	free []regFree
}

// regError is raised with panic inside this file and turned into an ordinary
// error by regGuard, so a damaged hive cannot stop Bootbeam.
type regError string

func regFail(format string, args ...any) { panic(regError(fmt.Sprintf(format, args...))) }

func regGuard(err *error) {
	switch r := recover().(type) {
	case nil:
	case regError:
		*err = errors.New("Windows registry: " + string(r))
	default:
		*err = fmt.Errorf("Windows registry: %v", r)
	}
}

var regLE = binary.LittleEndian

func openRegHive(file []byte) (h *regHive, err error) {
	defer regGuard(&err)
	if len(file) < regBinBase+32 || string(file[:4]) != "regf" {
		regFail("not a registry file")
	}
	if regLE.Uint32(file[4:]) != regLE.Uint32(file[8:]) || regChecksum(file) != regLE.Uint32(file[508:]) {
		regFail("the registry was not saved completely; start Windows once and shut it down normally")
	}
	end := regBinBase + int(regLE.Uint32(file[0x28:]))
	if end > len(file) {
		regFail("the file is truncated")
	}
	h = &regHive{b: append([]byte(nil), file[:end]...)}
	for bin := regBinBase; bin < end; {
		size := int(regLE.Uint32(h.b[bin+8:]))
		if string(h.b[bin:bin+4]) != "hbin" || size < 0x1000 || size%0x1000 != 0 || bin+size > end {
			regFail("damaged at %#x", bin)
		}
		for p := bin + 32; p < bin+size; {
			n := int(int32(regLE.Uint32(h.b[p:])))
			if n > 0 {
				h.free = append(h.free, regFree{uint32(p - regBinBase), uint32(n)})
			} else {
				n = -n
			}
			if n < 8 || n%8 != 0 || p+n > bin+size {
				regFail("damaged at %#x", p)
			}
			p += n
		}
		bin += size
	}
	if h.sig(uint32(h.root())) != "nk" {
		regFail("no root key")
	}
	return h, nil
}

func regChecksum(b []byte) uint32 {
	var x uint32
	for i := 0; i < 508; i += 4 {
		x ^= regLE.Uint32(b[i:])
	}
	switch x {
	case 0:
		return 1
	case 0xffffffff:
		return 0xfffffffe
	}
	return x
}

// bytes finishes the header and returns the file contents.
func (h *regHive) bytes() []byte {
	seq := regLE.Uint32(h.b[4:]) + 1
	regLE.PutUint32(h.b[4:], seq)
	regLE.PutUint32(h.b[8:], seq)
	regLE.PutUint32(h.b[0x28:], uint32(len(h.b)-regBinBase))
	regLE.PutUint32(h.b[508:], regChecksum(h.b))
	return h.b
}

func (h *regHive) root() regKey { return regKey(regLE.Uint32(h.b[0x24:])) }

// cell returns the contents of a used cell. The slice is only valid until the
// next allocation.
func (h *regHive) cell(off uint32) []byte {
	p := int(off) + regBinBase
	if off == 0xffffffff || p+4 > len(h.b) {
		regFail("bad reference %#x", off)
	}
	n := -int(int32(regLE.Uint32(h.b[p:])))
	if n < 8 || p+n > len(h.b) {
		regFail("bad cell %#x", off)
	}
	return h.b[p+4 : p+n]
}

func (h *regHive) sig(off uint32) string { return string(h.cell(off)[:2]) }

// alloc returns a zeroed cell holding at least n bytes.
func (h *regHive) alloc(n int) uint32 {
	size := uint32(n+4+7) &^ 7
	best := -1
	for i, f := range h.free {
		if f.size >= size && (best < 0 || f.size < h.free[best].size) {
			best = i
		}
	}
	if best < 0 {
		start := len(h.b)
		grow := int(size+32+0xfff) &^ 0xfff
		h.b = append(h.b, make([]byte, grow)...)
		copy(h.b[start:], "hbin")
		regLE.PutUint32(h.b[start+4:], uint32(start-regBinBase))
		regLE.PutUint32(h.b[start+8:], uint32(grow))
		h.free = append(h.free, regFree{uint32(start - regBinBase + 32), uint32(grow - 32)})
		best = len(h.free) - 1
		regLE.PutUint32(h.b[start+32:], uint32(grow-32))
	}
	f := h.free[best]
	if rest := f.size - size; rest >= 8 {
		h.free[best] = regFree{f.off + size, rest}
		regLE.PutUint32(h.b[regBinBase+f.off+size:], rest)
	} else {
		size = f.size
		h.free = append(h.free[:best], h.free[best+1:]...)
	}
	p := regBinBase + f.off
	regLE.PutUint32(h.b[p:], uint32(-int32(size)))
	for i := p + 4; i < p+size; i++ {
		h.b[i] = 0
	}
	return f.off
}

func (h *regHive) release(off uint32) {
	if off == 0xffffffff || off == 0 {
		return
	}
	size := uint32(len(h.cell(off)) + 4)
	regLE.PutUint32(h.b[regBinBase+off:], size)
	h.free = append(h.free, regFree{off, size})
}

func utf16LE(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := make([]byte, 2*len(u))
	for i, c := range u {
		regLE.PutUint16(b[2*i:], c)
	}
	return b
}

func fromUTF16LE(b []byte) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = regLE.Uint16(b[2*i:])
	}
	return string(utf16.Decode(u))
}

func regName(b []byte, ascii bool) string {
	if !ascii {
		return fromUTF16LE(b)
	}
	r := make([]rune, len(b))
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}

// regEncodeName returns a name as stored in the hive and whether it uses one
// byte per character.
func regEncodeName(s string) ([]byte, bool) {
	b := make([]byte, 0, len(s))
	for _, r := range s {
		if r > 0x7f {
			return utf16LE(s), false
		}
		b = append(b, byte(r))
	}
	return b, true
}

func (h *regHive) name(k regKey) string {
	c := h.cell(uint32(k))
	return regName(c[76:76+int(regLE.Uint16(c[72:]))], regLE.Uint16(c[2:])&0x20 != 0)
}

func (h *regHive) listKeys(off uint32, depth int, out []regKey) []regKey {
	c := h.cell(off)
	n := int(regLE.Uint16(c[2:]))
	step := 4
	switch string(c[:2]) {
	case "lf", "lh":
		step = 8
	case "li":
	case "ri":
		if depth > 2 {
			regFail("bad subkey list")
		}
		for i := 0; i < n; i++ {
			out = h.listKeys(regLE.Uint32(c[4+4*i:]), depth+1, out)
		}
		return out
	default:
		regFail("bad subkey list")
	}
	for i := 0; i < n; i++ {
		out = append(out, regKey(regLE.Uint32(c[4+step*i:])))
	}
	return out
}

func (h *regHive) subkeys(k regKey) []regKey {
	if k == 0 {
		return nil
	}
	c := h.cell(uint32(k))
	if regLE.Uint32(c[20:]) == 0 {
		return nil
	}
	return h.listKeys(regLE.Uint32(c[28:]), 0, nil)
}

// find follows a path such as `Control\Class` below k; it returns zero when a
// key on the way does not exist.
func (h *regHive) find(k regKey, path string) regKey {
	for _, part := range strings.Split(path, `\`) {
		next := regKey(0)
		for _, s := range h.subkeys(k) {
			if strings.EqualFold(h.name(s), part) {
				next = s
				break
			}
		}
		if next == 0 {
			return 0
		}
		k = next
	}
	return k
}

func (h *regHive) valueCells(k regKey) []uint32 {
	if k == 0 {
		return nil
	}
	c := h.cell(uint32(k))
	n := int(regLE.Uint32(c[36:]))
	if n == 0 {
		return nil
	}
	l := h.cell(regLE.Uint32(c[40:]))
	out := make([]uint32, n)
	for i := range out {
		out[i] = regLE.Uint32(l[4*i:])
	}
	return out
}

func (h *regHive) valueName(off uint32) string {
	c := h.cell(off)
	return regName(c[20:20+int(regLE.Uint16(c[2:]))], regLE.Uint16(c[16:])&1 != 0)
}

func (h *regHive) valueData(off uint32) regVal {
	c := h.cell(off)
	v := regVal{name: h.valueName(off), typ: regLE.Uint32(c[12:])}
	n := regLE.Uint32(c[4:])
	if n&0x80000000 != 0 {
		v.data = append([]byte(nil), c[8:8+min(int(n&0x7fffffff), 4)]...)
		return v
	}
	if n == 0 {
		return v
	}
	d := h.cell(regLE.Uint32(c[8:]))
	if n > regDataMax && string(d[:2]) == "db" {
		list := h.cell(regLE.Uint32(d[4:]))
		for i := 0; i < int(regLE.Uint16(d[2:])); i++ {
			seg := h.cell(regLE.Uint32(list[4*i:]))
			v.data = append(v.data, seg[:min(len(seg), regDataMax)]...)
		}
		if len(v.data) < int(n) {
			regFail("value %q is truncated", v.name)
		}
		v.data = v.data[:n]
		return v
	}
	v.data = append([]byte(nil), d[:n]...)
	return v
}

func (h *regHive) values(k regKey) []regVal {
	var out []regVal
	for _, off := range h.valueCells(k) {
		out = append(out, h.valueData(off))
	}
	return out
}

func (h *regHive) value(k regKey, name string) (regVal, bool) {
	if k == 0 {
		return regVal{}, false
	}
	for _, off := range h.valueCells(k) {
		if strings.EqualFold(h.valueName(off), name) {
			return h.valueData(off), true
		}
	}
	return regVal{}, false
}

func (h *regHive) text(k regKey, name string) string {
	v, _ := h.value(k, name)
	return v.text()
}

func (h *regHive) dword(k regKey, name string, def uint32) uint32 {
	if v, ok := h.value(k, name); ok && len(v.data) >= 4 {
		return regLE.Uint32(v.data)
	}
	return def
}

func (v regVal) text() string { return strings.TrimRight(fromUTF16LE(v.data), "\x00") }

func (v regVal) multi() []string {
	var out []string
	for _, s := range strings.Split(fromUTF16LE(v.data), "\x00") {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func regText(s string) []byte { return utf16LE(s + "\x00") }
func regMulti(l []string) []byte {
	return utf16LE(strings.Join(l, "\x00") + "\x00\x00")
}
func regDword(n uint32) []byte { return regLE.AppendUint32(nil, n) }

func (h *regHive) set(k regKey, name string, typ uint32, data []byte) {
	if len(data) > regDataMax {
		regFail("value %q is too large", name)
	}
	target := uint32(0)
	for _, off := range h.valueCells(k) {
		if strings.EqualFold(h.valueName(off), name) {
			target = off
			c := h.cell(off)
			if n := regLE.Uint32(c[4:]); n&0x80000000 == 0 && n > 0 {
				old := regLE.Uint32(c[8:])
				if n > regDataMax && h.sig(old) == "db" {
					regFail("value %q is too large", name)
				}
				h.release(old)
			}
			break
		}
	}
	raw, ascii := regEncodeName(name)
	if target == 0 {
		target = h.alloc(20 + len(raw))
		c := h.cell(target)
		copy(c, "vk")
		regLE.PutUint16(c[2:], uint16(len(raw)))
		if ascii {
			regLE.PutUint16(c[16:], 1)
		}
		copy(c[20:], raw)
		cells := append(h.valueCells(k), target)
		h.setValueCells(k, cells)
	}
	place := uint32(0)
	size := uint32(len(data))
	if len(data) > 4 {
		place = h.alloc(len(data))
		copy(h.cell(place), data)
	} else {
		size |= 0x80000000
		var small [4]byte
		copy(small[:], data)
		place = regLE.Uint32(small[:])
	}
	c := h.cell(target)
	regLE.PutUint32(c[4:], size)
	regLE.PutUint32(c[8:], place)
	regLE.PutUint32(c[12:], typ)
	n := h.cell(uint32(k))
	regLE.PutUint32(n[60:], max(regLE.Uint32(n[60:]), uint32(2*len([]rune(name)))))
	regLE.PutUint32(n[64:], max(regLE.Uint32(n[64:]), uint32(len(data))))
}

func (h *regHive) setValueCells(k regKey, cells []uint32) {
	c := h.cell(uint32(k))
	if regLE.Uint32(c[36:]) > 0 {
		h.release(regLE.Uint32(c[40:]))
	}
	list := uint32(0xffffffff)
	if len(cells) > 0 {
		list = h.alloc(4 * len(cells))
		l := h.cell(list)
		for i, v := range cells {
			regLE.PutUint32(l[4*i:], v)
		}
	}
	c = h.cell(uint32(k))
	regLE.PutUint32(c[36:], uint32(len(cells)))
	regLE.PutUint32(c[40:], list)
}

func (h *regHive) removeValue(k regKey, name string) {
	cells := h.valueCells(k)
	for i, off := range cells {
		if strings.EqualFold(h.valueName(off), name) {
			c := h.cell(off)
			if n := regLE.Uint32(c[4:]); n&0x80000000 == 0 && n > 0 && n <= regDataMax {
				h.release(regLE.Uint32(c[8:]))
			}
			h.release(off)
			h.setValueCells(k, append(cells[:i:i], cells[i+1:]...))
			return
		}
	}
}

func regUpper(s string) string { return strings.ToUpper(s) }

func regLess(a, b string) bool {
	x, y := utf16.Encode([]rune(regUpper(a))), utf16.Encode([]rune(regUpper(b)))
	for i := 0; i < len(x) && i < len(y); i++ {
		if x[i] != y[i] {
			return x[i] < y[i]
		}
	}
	return len(x) < len(y)
}

// create returns the named subkey of k, adding it when needed. A new key gets
// the permissions of like, or of k when like is zero.
func (h *regHive) create(k regKey, name string, like regKey) regKey {
	if s := h.find(k, name); s != 0 {
		return s
	}
	if like == 0 {
		like = k
	}
	raw, ascii := regEncodeName(name)
	off := h.alloc(76 + len(raw))
	from := h.cell(uint32(like))
	c := h.cell(off)
	copy(c, "nk")
	if ascii {
		regLE.PutUint16(c[2:], 0x20)
	}
	copy(c[4:12], from[4:12])
	regLE.PutUint32(c[16:], uint32(k))
	regLE.PutUint32(c[28:], 0xffffffff)
	regLE.PutUint32(c[32:], 0xffffffff)
	regLE.PutUint32(c[40:], 0xffffffff)
	sk := regLE.Uint32(from[44:])
	regLE.PutUint32(c[44:], sk)
	regLE.PutUint32(c[48:], 0xffffffff)
	regLE.PutUint16(c[72:], uint16(len(raw)))
	copy(c[76:], raw)
	s := h.cell(sk)
	if string(s[:2]) != "sk" {
		regFail("bad permissions record")
	}
	regLE.PutUint32(s[12:], regLE.Uint32(s[12:])+1)

	keys := append(h.subkeys(k), regKey(off))
	h.setSubkeys(k, keys)
	p := h.cell(uint32(k))
	regLE.PutUint32(p[52:], max(regLE.Uint32(p[52:]), uint32(2*len([]rune(name)))))
	return regKey(off)
}

func (h *regHive) freeList(off uint32) {
	c := h.cell(off)
	if string(c[:2]) == "ri" {
		var leaves []uint32
		for i := 0; i < int(regLE.Uint16(c[2:])); i++ {
			leaves = append(leaves, regLE.Uint32(c[4+4*i:]))
		}
		for _, l := range leaves {
			h.release(l)
		}
	}
	h.release(off)
}

func (h *regHive) setSubkeys(k regKey, keys []regKey) {
	names := make(map[regKey]string, len(keys))
	for _, s := range keys {
		names[s] = h.name(s)
	}
	sort.SliceStable(keys, func(i, j int) bool { return regLess(names[keys[i]], names[keys[j]]) })
	c := h.cell(uint32(k))
	if regLE.Uint32(c[20:]) > 0 {
		h.freeList(regLE.Uint32(c[28:]))
	}
	hashed := regLE.Uint32(h.b[0x18:]) >= 5 // lh lists came with hive version 1.5
	leaf := func(part []regKey) uint32 {
		off := h.alloc(4 + 8*len(part))
		c := h.cell(off)
		copy(c, "lf")
		if hashed {
			copy(c, "lh")
		}
		regLE.PutUint16(c[2:], uint16(len(part)))
		for i, s := range part {
			regLE.PutUint32(c[4+8*i:], uint32(s))
			if hashed {
				var sum uint32
				for _, u := range utf16.Encode([]rune(regUpper(names[s]))) {
					sum = sum*37 + uint32(u)
				}
				regLE.PutUint32(c[8+8*i:], sum)
			} else {
				hint, _ := regEncodeName(names[s])
				copy(c[8+8*i:12+8*i], hint)
			}
		}
		return off
	}
	list := uint32(0xffffffff)
	switch {
	case len(keys) == 0:
	case len(keys) <= 2*regListMax:
		list = leaf(keys)
	default:
		var leaves []uint32
		for rest := keys; len(rest) > 0; {
			n := min(regListMax, len(rest))
			leaves = append(leaves, leaf(rest[:n]))
			rest = rest[n:]
		}
		list = h.alloc(4 + 4*len(leaves))
		c := h.cell(list)
		copy(c, "ri")
		regLE.PutUint16(c[2:], uint16(len(leaves)))
		for i, l := range leaves {
			regLE.PutUint32(c[4+4*i:], l)
		}
	}
	c = h.cell(uint32(k))
	regLE.PutUint32(c[20:], uint32(len(keys)))
	regLE.PutUint32(c[28:], list)
}

func (h *regHive) ensure(k regKey, path string) regKey {
	for _, part := range strings.Split(path, `\`) {
		if part != "" {
			k = h.create(k, part, 0)
		}
	}
	return k
}

// remove deletes the named subkey of k and everything below it.
func (h *regHive) remove(k regKey, name string) {
	s := h.find(k, name)
	if s == 0 {
		return
	}
	var keep []regKey
	for _, other := range h.subkeys(k) {
		if other != s {
			keep = append(keep, other)
		}
	}
	h.setSubkeys(k, keep)
	h.discard(s)
}

func (h *regHive) discard(k regKey) {
	for _, s := range h.subkeys(k) {
		h.discard(s)
	}
	h.setSubkeys(k, nil)
	for _, v := range h.values(k) {
		h.removeValue(k, v.name)
	}
	if sk := h.cell(regLE.Uint32(h.cell(uint32(k))[44:])); regLE.Uint32(sk[12:]) > 1 {
		regLE.PutUint32(sk[12:], regLE.Uint32(sk[12:])-1)
	}
	h.release(uint32(k))
}

// regEdit changes texts (key names, value names and strings) and binary data
// while a key is cloned.
type regEdit struct {
	text func(string) string
	bin  func([]byte) []byte
}

// regIsText also covers device properties, whose type has 0xffff in the upper
// half and 0x12 (text) or 0x2012 (list of texts) in the lower.
func regIsText(typ uint32) bool {
	switch typ {
	case regSZ, regExpandSZ, regMultiSZ, 0xffff0012, 0xffff2012:
		return true
	}
	return false
}

// clone copies key from, with everything below it, to a subkey of parent.
func (h *regHive) clone(from, parent regKey, name string, edit regEdit) regKey {
	to := h.create(parent, name, from)
	for _, v := range h.values(from) {
		if regIsText(v.typ) && len(v.data)%2 == 0 {
			v.data = utf16LE(edit.text(fromUTF16LE(v.data)))
		} else if v.typ != regDWORD {
			v.data = edit.bin(v.data)
		}
		h.set(to, edit.text(v.name), v.typ, v.data)
	}
	for _, s := range h.subkeys(from) {
		h.clone(s, to, edit.text(h.name(s)), edit)
	}
	return to
}

// controlSet returns the key of the control set Windows will start with.
func (h *regHive) controlSet() regKey {
	cur := h.dword(h.find(h.root(), "Select"), "Current", 1)
	cs := h.find(h.root(), fmt.Sprintf("ControlSet%03d", cur))
	if cs == 0 {
		regFail("no current control set")
	}
	return cs
}
