package main

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// A small read-only SquashFS 4.0 reader. Bootbeam uses it to take a few kernel
// modules out of a live system's root image (NixOS's nix-store.squashfs, for
// example) without unpacking or mounting it: only the metadata and the blocks
// of the files that are asked for are read.
//
// Supported: gzip (zlib), xz and zstd compression, directories (basic and
// extended), regular files (basic and extended) with fragments and sparse
// blocks, symlinks as text. Other compressions return an error.

const (
	sqMagic         = 0x73717368
	sqMetaSize      = 8192
	sqInodeBasicDir = 1
	sqInodeBasicReg = 2
	sqInodeBasicSym = 3
	sqInodeExtDir   = 8
	sqInodeExtReg   = 9
	sqInodeExtSym   = 10
	sqNoFragment    = 0xFFFFFFFF
	sqUncompressed  = 1 << 24
)

type squashSuper struct {
	inodes      uint32
	blockSize   uint32
	fragments   uint32
	compression uint16
	blockLog    uint16
	flags       uint16
	ids         uint16
	rootInode   uint64
	bytesUsed   uint64
	idTable     uint64
	xattrTable  uint64
	inodeTable  uint64
	dirTable    uint64
	fragTable   uint64
}

type squashFS struct {
	r    io.ReaderAt
	size int64
	sb   squashSuper

	follow bool // lookup follows symbolic links
	mu     sync.Mutex
	meta   map[int64]sqMeta // metadata blocks by absolute offset
}

type sqMeta struct {
	data []byte
	next int64 // absolute offset of the block after this one
}

type squashInode struct {
	typ       uint16
	mode      uint16
	size      uint64
	blocksAt  uint64 // first data block (files)
	frag      uint32
	fragOff   uint32
	blockSize []uint32
	dirBlock  uint32 // directories: offset of the block in the directory table
	dirOff    uint16
	dirSize   uint32
	target    string // symlinks
}

func (i *squashInode) isDir() bool { return i.typ == sqInodeBasicDir || i.typ == sqInodeExtDir }
func (i *squashInode) isReg() bool { return i.typ == sqInodeBasicReg || i.typ == sqInodeExtReg }
func (i *squashInode) isSym() bool { return i.typ == sqInodeBasicSym || i.typ == sqInodeExtSym }

type squashEntry struct {
	Name string
	Type uint16
	Ref  uint64 // inode reference: block offset in the inode table <<16 | offset in the block
}

var (
	sqZstdOnce sync.Once
	sqZstdDec  *zstd.Decoder
)

func openSquashFS(r io.ReaderAt, size int64) (*squashFS, error) {
	var h [96]byte
	if _, err := r.ReadAt(h[:], 0); err != nil {
		return nil, err
	}
	le := binary.LittleEndian
	if le.Uint32(h[0:]) != sqMagic {
		return nil, errors.New("not a SquashFS image")
	}
	if le.Uint16(h[28:]) != 4 {
		return nil, errors.New("only SquashFS version 4 is supported")
	}
	s := squashSuper{
		inodes:      le.Uint32(h[4:]),
		blockSize:   le.Uint32(h[12:]),
		fragments:   le.Uint32(h[16:]),
		compression: le.Uint16(h[20:]),
		blockLog:    le.Uint16(h[22:]),
		flags:       le.Uint16(h[24:]),
		ids:         le.Uint16(h[26:]),
		rootInode:   le.Uint64(h[32:]),
		bytesUsed:   le.Uint64(h[40:]),
		idTable:     le.Uint64(h[48:]),
		xattrTable:  le.Uint64(h[56:]),
		inodeTable:  le.Uint64(h[64:]),
		dirTable:    le.Uint64(h[72:]),
		fragTable:   le.Uint64(h[80:]),
	}
	if s.blockSize == 0 || s.blockSize > 1<<20 || s.blockSize != 1<<s.blockLog {
		return nil, errors.New("bad SquashFS block size")
	}
	if s.compression != 1 && s.compression != 4 && s.compression != 6 {
		return nil, fmt.Errorf("SquashFS compression %d is not supported (only gzip, xz and zstd)", s.compression)
	}
	return &squashFS{r: r, size: size, sb: s, meta: map[int64]sqMeta{}}, nil
}

// decompress inflates one block. max is the largest size it may produce.
func (s *squashFS) decompress(src []byte, max int) ([]byte, error) {
	switch s.sb.compression {
	case 1:
		zr, err := zlib.NewReader(bytes.NewReader(src))
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		out, err := io.ReadAll(io.LimitReader(zr, int64(max)+1))
		if err != nil {
			return nil, err
		}
		if len(out) > max {
			return nil, errors.New("SquashFS block larger than expected")
		}
		return out, nil
	case 6:
		sqZstdOnce.Do(func() { sqZstdDec, _ = zstd.NewReader(nil) })
		if sqZstdDec == nil {
			return nil, errors.New("zstd decoder is not available")
		}
		out, err := sqZstdDec.DecodeAll(src, nil)
		if err != nil {
			return nil, err
		}
		if len(out) > max {
			return nil, errors.New("SquashFS block larger than expected")
		}
		return out, nil
	case 4:
		out, err := xzDecode(src)
		if err != nil {
			return nil, err
		}
		if len(out) > max {
			return nil, errors.New("SquashFS block larger than expected")
		}
		return out, nil
	}
	return nil, errors.New("unsupported SquashFS compression")
}

// metaBlock reads (and caches) the metadata block whose header is at off.
func (s *squashFS) metaBlock(off int64) (sqMeta, error) {
	s.mu.Lock()
	if m, ok := s.meta[off]; ok {
		s.mu.Unlock()
		return m, nil
	}
	s.mu.Unlock()
	var hdr [2]byte
	if _, err := s.r.ReadAt(hdr[:], off); err != nil {
		return sqMeta{}, err
	}
	h := binary.LittleEndian.Uint16(hdr[:])
	n := int(h & 0x7FFF)
	if n == 0 || n > sqMetaSize {
		return sqMeta{}, errors.New("bad SquashFS metadata block")
	}
	buf := make([]byte, n)
	if _, err := s.r.ReadAt(buf, off+2); err != nil {
		return sqMeta{}, err
	}
	if h&0x8000 == 0 {
		var err error
		if buf, err = s.decompress(buf, sqMetaSize); err != nil {
			return sqMeta{}, err
		}
	}
	m := sqMeta{data: buf, next: off + 2 + int64(n)}
	s.mu.Lock()
	if len(s.meta) > 4096 {
		s.meta = map[int64]sqMeta{}
	}
	s.meta[off] = m
	s.mu.Unlock()
	return m, nil
}

// metaReader reads across consecutive metadata blocks.
type metaReader struct {
	s    *squashFS
	cur  []byte
	next int64
}

// newMetaReader starts at byte skip of the metadata block that begins at off.
func (s *squashFS) newMetaReader(off int64, skip int) (*metaReader, error) {
	m, err := s.metaBlock(off)
	if err != nil {
		return nil, err
	}
	if skip > len(m.data) {
		return nil, errors.New("bad SquashFS metadata offset")
	}
	return &metaReader{s: s, cur: m.data[skip:], next: m.next}, nil
}

func (m *metaReader) Read(p []byte) (int, error) {
	for len(m.cur) == 0 {
		if m.next >= m.s.size {
			return 0, io.EOF
		}
		b, err := m.s.metaBlock(m.next)
		if err != nil {
			return 0, err
		}
		m.cur, m.next = b.data, b.next
	}
	n := copy(p, m.cur)
	m.cur = m.cur[n:]
	return n, nil
}

func (m *metaReader) full(n int) ([]byte, error) {
	b := make([]byte, n)
	_, err := io.ReadFull(m, b)
	return b, err
}

func (s *squashFS) readInode(ref uint64) (*squashInode, error) {
	mr, err := s.newMetaReader(int64(s.sb.inodeTable)+int64(ref>>16), int(ref&0xFFFF))
	if err != nil {
		return nil, err
	}
	le := binary.LittleEndian
	h, err := mr.full(16)
	if err != nil {
		return nil, err
	}
	in := &squashInode{typ: le.Uint16(h[0:]), mode: le.Uint16(h[2:]), frag: sqNoFragment}
	bs := uint64(s.sb.blockSize)
	switch in.typ {
	case sqInodeBasicDir:
		b, err := mr.full(16)
		if err != nil {
			return nil, err
		}
		in.dirBlock = le.Uint32(b[0:])
		in.dirSize = uint32(le.Uint16(b[8:]))
		in.dirOff = le.Uint16(b[10:])
	case sqInodeExtDir:
		b, err := mr.full(24)
		if err != nil {
			return nil, err
		}
		in.dirSize = le.Uint32(b[4:])
		in.dirBlock = le.Uint32(b[8:])
		in.dirOff = le.Uint16(b[18:])
		// The index (for fast lookups) is not needed: directories are scanned.
		for i, n := 0, int(le.Uint16(b[16:])); i < n; i++ {
			ib, err := mr.full(12)
			if err != nil {
				return nil, err
			}
			if _, err := mr.full(int(le.Uint32(ib[8:])) + 1); err != nil {
				return nil, err
			}
		}
	case sqInodeBasicReg:
		b, err := mr.full(16)
		if err != nil {
			return nil, err
		}
		in.blocksAt = uint64(le.Uint32(b[0:]))
		in.frag = le.Uint32(b[4:])
		in.fragOff = le.Uint32(b[8:])
		in.size = uint64(le.Uint32(b[12:]))
	case sqInodeExtReg:
		b, err := mr.full(40)
		if err != nil {
			return nil, err
		}
		in.blocksAt = le.Uint64(b[0:])
		in.size = le.Uint64(b[8:])
		in.frag = le.Uint32(b[28:])
		in.fragOff = le.Uint32(b[32:])
	case sqInodeBasicSym, sqInodeExtSym:
		b, err := mr.full(8)
		if err != nil {
			return nil, err
		}
		t, err := mr.full(int(le.Uint32(b[4:])))
		if err != nil {
			return nil, err
		}
		in.target = string(t)
		return in, nil
	default:
		return in, nil // devices, fifos, sockets: nothing to read
	}
	if in.isReg() {
		n := in.size / bs
		if in.frag == sqNoFragment && in.size%bs != 0 {
			n++
		}
		if n > 1<<24 {
			return nil, errors.New("SquashFS file has too many blocks")
		}
		raw, err := mr.full(int(n) * 4)
		if err != nil {
			return nil, err
		}
		in.blockSize = make([]uint32, n)
		for i := range in.blockSize {
			in.blockSize[i] = le.Uint32(raw[i*4:])
		}
	}
	return in, nil
}

// readDir lists a directory.
func (s *squashFS) readDir(in *squashInode) ([]squashEntry, error) {
	if !in.isDir() {
		return nil, errors.New("not a directory")
	}
	if in.dirSize < 3 {
		return nil, nil
	}
	mr, err := s.newMetaReader(int64(s.sb.dirTable)+int64(in.dirBlock), int(in.dirOff))
	if err != nil {
		return nil, err
	}
	data, err := mr.full(int(in.dirSize) - 3)
	if err != nil {
		return nil, err
	}
	le := binary.LittleEndian
	var out []squashEntry
	for p := 0; p+12 <= len(data); {
		count := int(le.Uint32(data[p:])) + 1
		start := uint64(le.Uint32(data[p+4:]))
		p += 12
		for i := 0; i < count; i++ {
			if p+8 > len(data) {
				return nil, errors.New("truncated SquashFS directory")
			}
			off := uint64(le.Uint16(data[p:]))
			typ := le.Uint16(data[p+4:])
			nl := int(le.Uint16(data[p+6:])) + 1
			p += 8
			if p+nl > len(data) {
				return nil, errors.New("truncated SquashFS directory")
			}
			out = append(out, squashEntry{Name: string(data[p : p+nl]), Type: typ, Ref: start<<16 | off})
			p += nl
		}
	}
	return out, nil
}

func (s *squashFS) root() (*squashInode, error) { return s.readInode(s.sb.rootInode) }

// lookup finds a path (slash separated). Symbolic links are not followed unless
// s.follow is set; then a link to an absolute path is read relative to the
// squashfs root, with a leading /nix/store/ removed (the layout of a Nix store).
func (s *squashFS) lookup(p string) (*squashInode, error) {
	cur, err := s.root()
	if err != nil {
		return nil, err
	}
	parts := strings.Split(strings.Trim(p, "/"), "/")
	var walked []string // directories already entered, for relative links
	links := 0
	for len(parts) > 0 {
		part := parts[0]
		parts = parts[1:]
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			if s.follow && len(walked) > 0 {
				walked = walked[:len(walked)-1]
				return s.lookup(strings.Join(append(append([]string{}, walked...), parts...), "/"))
			}
			return nil, fmt.Errorf("%s: not found", p)
		}
		if !cur.isDir() {
			return nil, fmt.Errorf("%s: not a directory", p)
		}
		ents, err := s.readDir(cur)
		if err != nil {
			return nil, err
		}
		found := false
		for _, e := range ents {
			if e.Name == part {
				if cur, err = s.readInode(e.Ref); err != nil {
					return nil, err
				}
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("%s: not found", p)
		}
		if s.follow && cur.isSym() {
			if links++; links > 20 {
				return nil, fmt.Errorf("%s: too many links", p)
			}
			t := cur.target
			var base []string
			if strings.HasPrefix(t, "/") {
				t = strings.TrimPrefix(strings.TrimPrefix(t, "/"), "nix/store/")
			} else {
				base = walked
			}
			return s.lookup(strings.Join(append(append(append([]string{}, base...), t), parts...), "/"))
		}
		walked = append(walked, part)
	}
	return cur, nil
}

// list returns the names in a directory.
func (s *squashFS) list(p string) ([]string, error) {
	in, err := s.lookup(p)
	if err != nil {
		return nil, err
	}
	ents, err := s.readDir(in)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(ents))
	for i, e := range ents {
		names[i] = e.Name
	}
	return names, nil
}

// readFile returns a regular file's contents; max limits what is read.
func (s *squashFS) readFile(p string, max int64) ([]byte, error) {
	in, err := s.lookup(p)
	if err != nil {
		return nil, err
	}
	if !in.isReg() {
		return nil, fmt.Errorf("%s: not a regular file", p)
	}
	if int64(in.size) > max {
		return nil, fmt.Errorf("%s: %d bytes is larger than the limit", p, in.size)
	}
	return s.fileData(in)
}

func (s *squashFS) fileData(in *squashInode) ([]byte, error) {
	bs := int64(s.sb.blockSize)
	out := make([]byte, 0, in.size)
	pos := int64(in.blocksAt)
	for i, sz := range in.blockSize {
		want := bs
		if rest := int64(in.size) - int64(len(out)); rest < want {
			want = rest
		}
		n := int64(sz &^ sqUncompressed)
		if n == 0 { // a sparse block: zeros
			out = append(out, make([]byte, want)...)
			continue
		}
		buf := make([]byte, n)
		if _, err := s.r.ReadAt(buf, pos); err != nil {
			return nil, fmt.Errorf("block %d: %w", i, err)
		}
		pos += n
		if sz&sqUncompressed == 0 {
			var err error
			if buf, err = s.decompress(buf, int(bs)); err != nil {
				return nil, fmt.Errorf("block %d: %w", i, err)
			}
		}
		out = append(out, buf...)
	}
	if in.frag != sqNoFragment {
		tail := int64(in.size) - int64(len(out))
		fb, err := s.fragmentBlock(in.frag)
		if err != nil {
			return nil, err
		}
		if int64(in.fragOff)+tail > int64(len(fb)) {
			return nil, errors.New("bad SquashFS fragment")
		}
		out = append(out, fb[in.fragOff:int64(in.fragOff)+tail]...)
	}
	if int64(len(out)) != int64(in.size) {
		return nil, errors.New("SquashFS file size does not match its blocks")
	}
	return out, nil
}

func (s *squashFS) fragmentBlock(idx uint32) ([]byte, error) {
	if idx >= s.sb.fragments {
		return nil, errors.New("bad SquashFS fragment index")
	}
	le := binary.LittleEndian
	var ptr [8]byte
	if _, err := s.r.ReadAt(ptr[:], int64(s.sb.fragTable)+8*int64(idx/512)); err != nil {
		return nil, err
	}
	mr, err := s.newMetaReader(int64(le.Uint64(ptr[:])), 0)
	if err != nil {
		return nil, err
	}
	if _, err := mr.full(int(idx%512) * 16); err != nil {
		return nil, err
	}
	e, err := mr.full(16)
	if err != nil {
		return nil, err
	}
	start := int64(le.Uint64(e[0:]))
	sz := le.Uint32(e[8:])
	n := int64(sz &^ sqUncompressed)
	buf := make([]byte, n)
	if _, err := s.r.ReadAt(buf, start); err != nil {
		return nil, err
	}
	if sz&sqUncompressed != 0 {
		return buf, nil
	}
	return s.decompress(buf, int(s.sb.blockSize))
}
