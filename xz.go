package main

import (
	"errors"
	"fmt"
)

// A small .xz reader. Debian's installer packages (.udeb) keep their files in
// data.tar.xz, and Go's standard library has no xz decoder. This reads the
// container (one stream, any number of blocks) and the LZMA2 filter, which is
// the only one dpkg and xz use by default. Checksums are not verified: the
// packages come from the ISO that is being served.

var errXZ = errors.New("not a supported .xz file")

func xzDecode(src []byte) (out []byte, err error) {
	defer func() {
		if r := recover(); r != nil { // damaged data must not take the server down
			out, err = nil, fmt.Errorf("xz: damaged data (%v)", r)
		}
	}()
	if len(src) < 12 || string(src[:6]) != "\xfd7zXZ\x00" {
		return nil, errXZ
	}
	checkSize := map[byte]int{0: 0, 1: 4, 4: 8, 10: 32}
	cs, ok := checkSize[src[7]&0x0f]
	if !ok {
		return nil, fmt.Errorf("xz: unknown check type %d", src[7]&0x0f)
	}
	pos := 12
	for {
		if pos >= len(src) {
			return nil, errors.New("xz: truncated")
		}
		if src[pos] == 0 { // the index follows: no more blocks
			return out, nil
		}
		hsize := (int(src[pos]) + 1) * 4
		if pos+hsize > len(src) {
			return nil, errors.New("xz: truncated block header")
		}
		h := src[pos+1 : pos+hsize-4]
		flags := h[0]
		hp := 1
		varint := func() (uint64, error) {
			var v uint64
			for s := uint(0); s < 63; s += 7 {
				if hp >= len(h) {
					return 0, errors.New("xz: bad block header")
				}
				b := h[hp]
				hp++
				v |= uint64(b&0x7f) << s
				if b&0x80 == 0 {
					return v, nil
				}
			}
			return 0, errors.New("xz: bad number")
		}
		if flags&0x40 != 0 {
			if _, err := varint(); err != nil {
				return nil, err
			}
		}
		if flags&0x80 != 0 {
			if _, err := varint(); err != nil {
				return nil, err
			}
		}
		if flags&0x03 != 0 {
			return nil, errors.New("xz: more than one filter is not supported")
		}
		id, err := varint()
		if err != nil {
			return nil, err
		}
		if id != 0x21 {
			return nil, fmt.Errorf("xz: filter %#x is not LZMA2", id)
		}
		pos += hsize
		n, err := lzma2Decode(src[pos:], &out)
		if err != nil {
			return nil, err
		}
		pos += n
		pos += (4 - n%4) % 4 // block padding
		pos += cs
	}
}

// ---------- LZMA2 / LZMA ----------

type lzmaState struct {
	lc, lp, pb uint
	probs      lzmaProbs
	state      int
	rep        [4]uint32

	src  []byte
	sp   int
	rng  uint32
	code uint32
	err  error
}

type lzmaLen struct {
	choice, choice2 uint16
	low, mid        [16][8]uint16
	high            [256]uint16
}

type lzmaProbs struct {
	isMatch    [12 << 4]uint16
	isRep      [12]uint16
	isRepG0    [12]uint16
	isRepG1    [12]uint16
	isRepG2    [12]uint16
	isRep0Long [12 << 4]uint16
	posSlot    [4][64]uint16
	posSpecial [256]uint16
	align      [16]uint16
	matchLen   lzmaLen
	repLen     lzmaLen
	literal    []uint16
}

func (p *lzmaProbs) reset(lc, lp uint) {
	one := func(s []uint16) {
		for i := range s {
			s[i] = 1024
		}
	}
	one(p.isMatch[:])
	one(p.isRep[:])
	one(p.isRepG0[:])
	one(p.isRepG1[:])
	one(p.isRepG2[:])
	one(p.isRep0Long[:])
	for i := range p.posSlot {
		one(p.posSlot[i][:])
	}
	one(p.posSpecial[:])
	one(p.align[:])
	for _, l := range []*lzmaLen{&p.matchLen, &p.repLen} {
		l.choice, l.choice2 = 1024, 1024
		for i := range l.low {
			one(l.low[i][:])
			one(l.mid[i][:])
		}
		one(l.high[:])
	}
	n := 0x300 << (lc + lp)
	if cap(p.literal) >= n {
		p.literal = p.literal[:n]
	} else {
		p.literal = make([]uint16, n)
	}
	one(p.literal)
}

func (s *lzmaState) next() byte {
	if s.sp >= len(s.src) {
		s.err = errors.New("xz: truncated data")
		return 0
	}
	b := s.src[s.sp]
	s.sp++
	return b
}

func (s *lzmaState) rcInit() {
	s.next() // always 0
	s.code = 0
	for i := 0; i < 4; i++ {
		s.code = s.code<<8 | uint32(s.next())
	}
	s.rng = 0xffffffff
}

func (s *lzmaState) bit(p *uint16) int {
	bound := (s.rng >> 11) * uint32(*p)
	var b int
	if s.code < bound {
		s.rng = bound
		*p += (2048 - *p) >> 5
	} else {
		s.rng -= bound
		s.code -= bound
		*p -= *p >> 5
		b = 1
	}
	if s.rng < 1<<24 {
		s.rng <<= 8
		s.code = s.code<<8 | uint32(s.next())
	}
	return b
}

func (s *lzmaState) tree(p []uint16, bits uint) uint32 {
	m := uint32(1)
	for i := uint(0); i < bits; i++ {
		m = m<<1 | uint32(s.bit(&p[m]))
	}
	return m - (1 << bits)
}

// treeReverse decodes bits (least significant first) with probabilities at
// p[off+m]; off may be -1 (the first slots of posSpecial start one before).
func (s *lzmaState) treeReverse(p []uint16, off int, bits uint) uint32 {
	m := uint32(1)
	var v uint32
	for i := uint(0); i < bits; i++ {
		b := uint32(s.bit(&p[off+int(m)]))
		m = m<<1 | b
		v |= b << i
	}
	return v
}

func (s *lzmaState) direct(bits uint) uint32 {
	var v uint32
	for ; bits > 0; bits-- {
		s.rng >>= 1
		var b uint32
		if s.code >= s.rng {
			s.code -= s.rng
			b = 1
		}
		v = v<<1 | b
		if s.rng < 1<<24 {
			s.rng <<= 8
			s.code = s.code<<8 | uint32(s.next())
		}
	}
	return v
}

func (s *lzmaState) length(l *lzmaLen, posState uint32) int {
	if s.bit(&l.choice) == 0 {
		return int(s.tree(l.low[posState][:], 3)) + 2
	}
	if s.bit(&l.choice2) == 0 {
		return int(s.tree(l.mid[posState][:], 3)) + 10
	}
	return int(s.tree(l.high[:], 8)) + 18
}

// lzma2Decode appends the decoded data to out and returns the number of input
// bytes used (up to and including the end marker).
func lzma2Decode(src []byte, out *[]byte) (int, error) {
	s := &lzmaState{src: src}
	havePropsAndDict := false
	for {
		c := int(s.next())
		if s.err != nil {
			return 0, s.err
		}
		if c == 0 {
			return s.sp, nil
		}
		if c < 0x80 { // stored chunk
			if c > 2 {
				return 0, errors.New("xz: bad LZMA2 control byte")
			}
			n := int(s.next())<<8 | int(s.next())
			n++
			if s.sp+n > len(src) {
				return 0, errors.New("xz: truncated data")
			}
			*out = append(*out, src[s.sp:s.sp+n]...)
			s.sp += n
			continue
		}
		unpacked := (c&0x1f)<<16 | int(s.next())<<8 | int(s.next())
		unpacked++
		packed := int(s.next())<<8 | int(s.next())
		packed++
		mode := (c >> 5) & 3
		if mode >= 2 {
			pr := uint(s.next())
			if pr >= 9*5*5 {
				return 0, errors.New("xz: bad LZMA properties")
			}
			s.lc = pr % 9
			pr /= 9
			s.lp = pr % 5
			s.pb = pr / 5
			if s.lc+s.lp > 4 {
				return 0, errors.New("xz: unsupported LZMA properties")
			}
			havePropsAndDict = true
		} else if !havePropsAndDict {
			return 0, errors.New("xz: LZMA chunk without properties")
		}
		if mode >= 1 {
			s.probs.reset(s.lc, s.lp)
			s.state = 0
			s.rep = [4]uint32{}
		}
		if s.err != nil {
			return 0, s.err
		}
		end := s.sp + packed
		if end > len(src) {
			return 0, errors.New("xz: truncated data")
		}
		s.src = src[:end]
		s.rcInit()
		if err := s.chunk(out, unpacked); err != nil {
			return 0, err
		}
		s.src = src
		s.sp = end
	}
}

func (s *lzmaState) chunk(out *[]byte, unpacked int) error {
	buf := *out
	limit := len(buf) + unpacked
	pbMask := uint32(1)<<s.pb - 1
	lpMask := uint32(1)<<s.lp - 1
	p := &s.probs
	for len(buf) < limit {
		if s.err != nil {
			return s.err
		}
		pos := uint32(len(buf))
		posState := pos & pbMask
		st := s.state
		if s.bit(&p.isMatch[st<<4+int(posState)]) == 0 {
			var prev uint32
			if len(buf) > 0 {
				prev = uint32(buf[len(buf)-1])
			}
			base := 0x300 * (((pos & lpMask) << s.lc) + (prev >> (8 - s.lc)))
			lit := p.literal[base : base+0x300]
			sym := uint32(1)
			if st >= 7 {
				if int(s.rep[0]) >= len(buf) {
					return errors.New("xz: bad distance")
				}
				mb := uint32(buf[len(buf)-int(s.rep[0])-1])
				off := uint32(0x100)
				for sym < 0x100 {
					mb <<= 1
					mbit := mb & off
					b := s.bit(&lit[off+mbit+sym])
					sym = sym<<1 | uint32(b)
					if b == 1 {
						off &= mbit
					} else {
						off &^= mbit
					}
				}
			} else {
				for sym < 0x100 {
					sym = sym<<1 | uint32(s.bit(&lit[sym]))
				}
			}
			buf = append(buf, byte(sym))
			switch {
			case st < 4:
				s.state = 0
			case st < 10:
				s.state = st - 3
			default:
				s.state = st - 6
			}
			continue
		}
		var n int
		if s.bit(&p.isRep[st]) == 0 {
			n = s.length(&p.matchLen, posState)
			s.rep[3], s.rep[2], s.rep[1] = s.rep[2], s.rep[1], s.rep[0]
			lenState := n - 2
			if lenState > 3 {
				lenState = 3
			}
			slot := s.tree(p.posSlot[lenState][:], 6)
			var dist uint32
			if slot < 4 {
				dist = slot
			} else {
				bits := uint(slot>>1) - 1
				dist = (2 | slot&1) << bits
				if slot < 14 {
					dist += s.treeReverse(p.posSpecial[:], int(dist)-int(slot)-1, bits)
				} else {
					dist += s.direct(bits-4) << 4
					dist += s.treeReverse(p.align[:], 0, 4)
				}
			}
			if dist == 0xffffffff {
				return errors.New("xz: unexpected end marker")
			}
			s.rep[0] = dist
			if st < 7 {
				s.state = 7
			} else {
				s.state = 10
			}
		} else {
			if s.bit(&p.isRepG0[st]) == 0 {
				if s.bit(&p.isRep0Long[st<<4+int(posState)]) == 0 { // short rep: one byte
					if int(s.rep[0]) >= len(buf) {
						return errors.New("xz: bad distance")
					}
					buf = append(buf, buf[len(buf)-int(s.rep[0])-1])
					if st < 7 {
						s.state = 9
					} else {
						s.state = 11
					}
					continue
				}
			} else {
				var d uint32
				if s.bit(&p.isRepG1[st]) == 0 {
					d = s.rep[1]
				} else {
					if s.bit(&p.isRepG2[st]) == 0 {
						d = s.rep[2]
					} else {
						d = s.rep[3]
						s.rep[3] = s.rep[2]
					}
					s.rep[2] = s.rep[1]
				}
				s.rep[1] = s.rep[0]
				s.rep[0] = d
			}
			n = s.length(&p.repLen, posState)
			if st < 7 {
				s.state = 8
			} else {
				s.state = 11
			}
		}
		if int(s.rep[0]) >= len(buf) {
			return errors.New("xz: bad distance")
		}
		if len(buf)+n > limit {
			return errors.New("xz: match runs past the chunk")
		}
		from := len(buf) - int(s.rep[0]) - 1
		for k := 0; k < n; k++ { // may overlap: copy byte by byte
			buf = append(buf, buf[from+k])
		}
	}
	*out = buf
	if s.err != nil {
		return s.err
	}
	return nil
}
