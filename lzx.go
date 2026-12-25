package main

// LZX decompression, the format Microsoft cabinets use for their compressed
// files (DRIVER.CAB, SP*.CAB, *.in_, *.sy_ on Windows 2000/XP/2003 media).
// It is a straight port of the documented LZX algorithm as used by CAB, in
// plain Go so Bootbeam can read driver files out of an ISO with no external
// tools.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	lzxFrameSize = 32768
	lzxMinMatch  = 2
	lzxMaxMatch  = 257
	lzxNumChars  = 256
	lzxNumPrim   = 7 // lengths 0..6 in the main tree, 7 means read a footer
	lzxNumSec    = 249
	lzxMaxBits   = 16
	lzxTableBits = 11

	lzxBlockVerbatim     = 1
	lzxBlockAligned      = 2
	lzxBlockUncompressed = 3
)

var (
	errLZXEmptyTree = errors.New("lzx: symbol needed from an empty huffman tree")
	errLZXStop      = errors.New("lzx: stop")
)

// lzxPositionSlots maps a window size (in bits, 15..21) to the number of
// position slots the LZX encoder uses for it.
var lzxPositionSlots = [...]int{30, 32, 34, 36, 38, 42, 50, 66, 98, 162, 290}

func lzxExtraBits(slot int) int {
	switch {
	case slot < 4:
		return 0
	case slot < 36:
		return slot/2 - 1
	default:
		return 17
	}
}

var lzxPositionBase = func() [290]int {
	var base [290]int
	for i := 1; i < len(base); i++ {
		base[i] = base[i-1] + 1<<uint(lzxExtraBits(i-1))
	}
	return base
}()

// lzxBits reads the bit stream: 16-bit little-endian words, most significant
// bit first. Bytes past the end read as zero, the same leniency the reference
// decoder has when its prefetch reaches the end of the compressed stream.
type lzxBits struct {
	src    io.Reader
	buf    [4096]byte
	pos, n int
	eof    bool
	bits   uint64
	nb     int
}

func (b *lzxBits) byteOrZero() byte {
	if b.pos >= b.n {
		if b.eof {
			return 0
		}
		for {
			n, err := b.src.Read(b.buf[:])
			if n > 0 {
				b.pos, b.n = 0, n
				break
			}
			if err != nil {
				b.eof = true
				return 0
			}
		}
	}
	c := b.buf[b.pos]
	b.pos++
	return c
}

func (b *lzxBits) ensure(k int) {
	for b.nb < k {
		b0 := uint64(b.byteOrZero())
		b1 := uint64(b.byteOrZero())
		b.bits |= (b0 | b1<<8) << uint(64-16-b.nb)
		b.nb += 16
	}
}

func (b *lzxBits) peek(k int) int {
	b.ensure(k)
	return int(b.bits >> uint(64-k))
}

func (b *lzxBits) remove(k int) {
	b.bits <<= uint(k)
	b.nb -= k
}

func (b *lzxBits) read(k int) int {
	if k == 0 {
		return 0
	}
	v := b.peek(k)
	b.remove(k)
	return v
}

// rawByte reads one byte from the stream ignoring any bits still buffered;
// callers only use it when the bit buffer is empty (uncompressed blocks).
func (b *lzxBits) rawByte() (byte, error) {
	if b.pos >= b.n {
		if b.eof {
			return 0, io.ErrUnexpectedEOF
		}
		for {
			n, err := b.src.Read(b.buf[:])
			if n > 0 {
				b.pos, b.n = 0, n
				break
			}
			if err != nil {
				b.eof = true
				return 0, io.ErrUnexpectedEOF
			}
		}
	}
	c := b.buf[b.pos]
	b.pos++
	return c, nil
}

// huffTree is a canonical Huffman decoding tree: codes of at most
// lzxTableBits are looked up directly, longer codes take the bit-by-bit path.
type huffTree struct {
	table  []uint32 // entry: symbol | code length << 16; 0 = not a short code
	count  [lzxMaxBits + 1]int
	first  [lzxMaxBits + 1]int
	firstS [lzxMaxBits + 1]int
	syms   []int
	empty  bool
}

func buildHuff(lengths []int) (*huffTree, error) {
	t := &huffTree{table: make([]uint32, 1<<lzxTableBits)}
	total := 0
	for _, l := range lengths {
		if l < 0 || l > lzxMaxBits {
			return nil, fmt.Errorf("lzx: bad huffman code length %d", l)
		}
		if l > 0 {
			t.count[l]++
			total++
		}
	}
	if total == 0 {
		t.empty = true
		return t, nil
	}
	code := 0
	for l := 1; l <= lzxMaxBits; l++ {
		t.first[l] = code
		t.firstS[l] = len(t.syms)
		cur := code
		for sym, sl := range lengths {
			if sl != l {
				continue
			}
			t.syms = append(t.syms, sym)
			if l <= lzxTableBits {
				base := cur << uint(lzxTableBits-l)
				entry := uint32(sym) | uint32(l)<<16
				for i := 0; i < 1<<uint(lzxTableBits-l); i++ {
					t.table[base+i] = entry
				}
			}
			cur++
		}
		if cur > 1<<uint(l) {
			return nil, errors.New("lzx: over-subscribed huffman tree")
		}
		code = cur << 1
	}
	return t, nil
}

func (t *huffTree) decode(b *lzxBits) (int, error) {
	if t.empty {
		return 0, errLZXEmptyTree
	}
	b.ensure(lzxMaxBits)
	if e := t.table[b.peek(lzxTableBits)]; e != 0 {
		b.remove(int(e >> 16))
		return int(e & 0xffff), nil
	}
	code := 0
	for l := 1; l <= lzxMaxBits; l++ {
		code = code<<1 | b.read(1)
		if c := code - t.first[l]; c >= 0 && c < t.count[l] {
			return t.syms[t.firstS[l]+c], nil
		}
	}
	return 0, errors.New("lzx: invalid huffman code")
}

// lzxDecoder decodes one LZX stream (one cabinet folder).
type lzxDecoder struct {
	bits          lzxBits
	windowBits    int
	windowSize    int
	window        []byte
	windowPosn    int
	framePosn     int
	frame         int
	offset        int
	length        int
	r0, r1, r2    int
	headerRead    bool
	intelStarted  bool
	intelFilesize int
	blockRemain   int
	blockLength   int
	blockType     int
	numOffsets    int
	mainLens      []int
	lenLens       []int
	mainTree      *huffTree
	lenTree       *huffTree
	alignedTree   *huffTree
}

func newLZXDecoder(src io.Reader, windowBits, outLen int) (*lzxDecoder, error) {
	if windowBits < 15 || windowBits > 21 {
		return nil, fmt.Errorf("lzx: unsupported window size 2^%d", windowBits)
	}
	d := &lzxDecoder{
		windowBits: windowBits,
		windowSize: 1 << uint(windowBits),
		length:     outLen,
		numOffsets: lzxPositionSlots[windowBits-15] << 3,
		r0:         1,
		r1:         1,
		r2:         1,
	}
	d.bits.src = src
	d.window = make([]byte, d.windowSize)
	d.mainLens = make([]int, lzxNumChars+d.numOffsets)
	d.lenLens = make([]int, lzxNumSec)
	return d, nil
}

func (d *lzxDecoder) readLens(br *lzxBits, lens []int, first, last int) error {
	var preLens [20]int
	for i := range preLens {
		preLens[i] = br.read(4)
	}
	pre, err := buildHuff(preLens[:])
	if err != nil {
		return err
	}
	if pre.empty {
		return errLZXEmptyTree
	}
	for x := first; x < last; {
		z, err := pre.decode(br)
		if err != nil {
			return err
		}
		switch z {
		case 17:
			y := br.read(4) + 4
			for ; y > 0 && x < last; y-- {
				lens[x] = 0
				x++
			}
		case 18:
			y := br.read(5) + 20
			for ; y > 0 && x < last; y-- {
				lens[x] = 0
				x++
			}
		case 19:
			y := br.read(1) + 4
			z2, err := pre.decode(br)
			if err != nil {
				return err
			}
			val := lens[x] - z2
			if val < 0 {
				val += 17
			}
			for ; y > 0 && x < last; y-- {
				lens[x] = val
				x++
			}
		default:
			val := lens[x] - z
			if val < 0 {
				val += 17
			}
			lens[x] = val
			x++
		}
	}
	return nil
}

func (d *lzxDecoder) readTrees(br *lzxBits) error {
	if err := d.readLens(br, d.mainLens, 0, lzxNumChars); err != nil {
		return err
	}
	if err := d.readLens(br, d.mainLens, lzxNumChars, len(d.mainLens)); err != nil {
		return err
	}
	t, err := buildHuff(d.mainLens)
	if err != nil {
		return err
	}
	if t.empty {
		return errLZXEmptyTree
	}
	d.mainTree = t
	if d.mainLens[0xE8] != 0 {
		d.intelStarted = true
	}
	if err := d.readLens(br, d.lenLens, 0, lzxNumSec); err != nil {
		return err
	}
	lt, err := buildHuff(d.lenLens)
	if err != nil {
		return err
	}
	d.lenTree = lt
	return nil
}

// lzxE8 undoes the executable call pre-processing LZX applies to frames.
func lzxE8(frame []byte, curpos, filesize int) {
	limit := len(frame) - 10
	for i := 0; i < limit; {
		if frame[i] != 0xE8 {
			i++
			curpos++
			continue
		}
		abs := int(int32(binary.LittleEndian.Uint32(frame[i+1:])))
		if abs >= -curpos && abs < filesize {
			rel := abs - curpos
			if abs < 0 {
				rel = abs + filesize
			}
			binary.LittleEndian.PutUint32(frame[i+1:], uint32(rel))
		}
		i += 5
		curpos += 5
	}
}

// run decodes the whole stream, handing each completed frame to emit.
func (d *lzxDecoder) run(emit func(frame []byte) error) error {
	br := &d.bits
	window := d.window
	windowPosn := d.windowPosn
	framePosn := d.framePosn
	r0, r1, r2 := d.r0, d.r1, d.r2
	for d.offset < d.length {
		frameSize := lzxFrameSize
		if rem := d.length - d.offset; rem < frameSize {
			frameSize = rem
		}
		if !d.headerRead {
			if br.read(1) != 0 {
				hi := br.read(16)
				lo := br.read(16)
				d.intelFilesize = (hi << 16) | lo
			}
			d.headerRead = true
		}
		bytesTodo := framePosn + frameSize - windowPosn
		for bytesTodo > 0 {
			if d.blockRemain == 0 {
				// An odd-sized uncompressed block is padded to a word.
				if d.blockType == lzxBlockUncompressed && d.blockLength&1 != 0 {
					if _, err := br.rawByte(); err != nil {
						return err
					}
				}
				d.blockType = br.read(3)
				hi := br.read(16)
				lo := br.read(8)
				d.blockLength = (hi << 8) | lo
				d.blockRemain = d.blockLength
				switch d.blockType {
				case lzxBlockAligned:
					var lens [8]int
					for i := range lens {
						lens[i] = br.read(3)
					}
					t, err := buildHuff(lens[:])
					if err != nil {
						return err
					}
					if t.empty {
						return errLZXEmptyTree
					}
					d.alignedTree = t
					if err := d.readTrees(br); err != nil {
						return err
					}
				case lzxBlockVerbatim:
					if err := d.readTrees(br); err != nil {
						return err
					}
				case lzxBlockUncompressed:
					d.intelStarted = true
					if br.nb == 0 {
						br.ensure(16)
					}
					br.bits = 0
					br.nb = 0
					var hdr [12]byte
					for i := range hdr {
						b, err := br.rawByte()
						if err != nil {
							return err
						}
						hdr[i] = b
					}
					r0 = int(binary.LittleEndian.Uint32(hdr[0:]))
					r1 = int(binary.LittleEndian.Uint32(hdr[4:]))
					r2 = int(binary.LittleEndian.Uint32(hdr[8:]))
					if r0 >= d.windowSize || r1 >= d.windowSize || r2 >= d.windowSize {
						return errors.New("lzx: repeated offset outside the window")
					}
				default:
					return fmt.Errorf("lzx: bad block type %d", d.blockType)
				}
			}
			thisRun := d.blockRemain
			if thisRun > bytesTodo {
				thisRun = bytesTodo
			}
			bytesTodo -= thisRun
			d.blockRemain -= thisRun
			switch d.blockType {
			case lzxBlockVerbatim, lzxBlockAligned:
				for thisRun > 0 {
					sym, err := d.mainTree.decode(br)
					if err != nil {
						return err
					}
					if sym < lzxNumChars {
						window[windowPosn] = byte(sym)
						windowPosn++
						thisRun--
						continue
					}
					sym -= lzxNumChars
					matchLength := sym & lzxNumPrim
					if matchLength == lzxNumPrim {
						footer, err := d.lenTree.decode(br)
						if err != nil {
							return err
						}
						matchLength += footer
					}
					matchLength += lzxMinMatch
					slot := sym >> 3
					matchOffset := 0
					switch slot {
					case 0:
						matchOffset = r0
					case 1:
						matchOffset = r1
						r1 = r0
						r0 = matchOffset
					case 2:
						matchOffset = r2
						r2 = r0
						r0 = matchOffset
					default:
						extra := lzxExtraBits(slot)
						if extra >= 3 && d.blockType == lzxBlockAligned {
							if extra > 3 {
								matchOffset += br.read(extra-3) << 3
							}
							ab, err := d.alignedTree.decode(br)
							if err != nil {
								return err
							}
							matchOffset += ab
						} else if extra > 0 {
							matchOffset += br.read(extra)
						}
						matchOffset += lzxPositionBase[slot] - 2
						r2 = r1
						r1 = r0
						r0 = matchOffset
					}
					if matchOffset <= 0 || windowPosn+matchLength > d.windowSize {
						return errors.New("lzx: match offset outside the window")
					}
					if matchOffset > windowPosn {
						if matchOffset > d.offset {
							return errors.New("lzx: match points before the start of the data")
						}
						src := d.windowSize - (matchOffset - windowPosn)
						dst := windowPosn
						for i := 0; i < matchLength; i++ {
							if src == d.windowSize {
								src = 0
							}
							window[dst] = window[src]
							dst++
							src++
						}
					} else {
						src := windowPosn - matchOffset
						for i := 0; i < matchLength; i++ {
							window[windowPosn+i] = window[src+i]
						}
					}
					windowPosn += matchLength
					thisRun -= matchLength
				}
				if thisRun < 0 {
					over := -thisRun
					if over > d.blockRemain {
						return errors.New("lzx: match overran the block")
					}
					d.blockRemain -= over
				}
			case lzxBlockUncompressed:
				if windowPosn+thisRun > d.windowSize {
					return errors.New("lzx: uncompressed block ran past the window")
				}
				for ; thisRun > 0; thisRun-- {
					b, err := br.rawByte()
					if err != nil {
						return err
					}
					window[windowPosn] = b
					windowPosn++
				}
			}
		}
		if windowPosn-framePosn != frameSize {
			return fmt.Errorf("lzx: decoded %d bytes for a %d-byte frame", windowPosn-framePosn, frameSize)
		}
		// The stream is word-aligned between frames.
		if br.nb > 0 {
			br.ensure(16)
		}
		if br.nb&15 != 0 {
			br.remove(br.nb & 15)
		}
		frame := window[framePosn : framePosn+frameSize]
		if d.intelStarted && d.intelFilesize != 0 && d.frame < 32768 && frameSize > 10 {
			buf := make([]byte, frameSize)
			copy(buf, frame)
			lzxE8(buf, d.offset, d.intelFilesize)
			frame = buf
		}
		if err := emit(frame); err != nil {
			if err == errLZXStop {
				return nil
			}
			return err
		}
		d.offset += frameSize
		d.frame++
		framePosn += frameSize
		if framePosn == d.windowSize {
			framePosn = 0
		}
		if windowPosn == d.windowSize {
			windowPosn = 0
		}
	}
	d.windowPosn = windowPosn
	d.framePosn = framePosn
	d.r0, d.r1, d.r2 = r0, r1, r2
	return nil
}
