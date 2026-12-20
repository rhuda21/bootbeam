package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"unicode/utf16"
)

// Minimal read-only UDF reader (ECMA-167 / UDF 1.02-2.60 with a plain physical
// partition). Windows ISOs usually carry their real file tree only as UDF; the
// ISO9660 side is a stub. Used as a fallback when a path isn't found there.
// Not supported: metadata/virtual partitions, multiple partitions, extended
// attributes beyond skipping them.

type udfNode struct{ lbn uint32 } // file entry, as a block inside the partition

type udfExtent struct {
	off  int64 // where this piece starts inside the file
	abs  int64 // absolute byte position in the image; -1 = hole (reads as zeros)
	size int64
}

type udfFile struct {
	size    int64
	dir     bool
	extents []udfExtent
	inline  []byte // data stored inside the file entry itself
}

type udfFS struct {
	f         *os.File
	partStart int64
	root      uint32
	mu        sync.Mutex
	cache     map[uint32][]isoEntry
}

func le16(b []byte) uint16 { return binary.LittleEndian.Uint16(b) }
func le32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }
func le64(b []byte) uint64 { return binary.LittleEndian.Uint64(b) }

func openUDF(f *os.File) (*udfFS, error) {
	buf := make([]byte, isoSector)
	if _, err := f.ReadAt(buf, 256*isoSector); err != nil || le16(buf) != 2 {
		return nil, errors.New("no UDF anchor")
	}
	vdsLen, vdsLoc := le32(buf[16:]), le32(buf[20:])
	if vdsLen > 1<<20 {
		vdsLen = 1 << 20
	}
	parts := map[uint16]int64{}
	var fsdLbn uint32
	mapPart := uint16(0)
	haveLVD := false
	for s := int64(0); s < int64(vdsLen)/isoSector; s++ {
		if _, err := f.ReadAt(buf, (int64(vdsLoc)+s)*isoSector); err != nil {
			break
		}
		switch le16(buf) {
		case 5: // partition descriptor
			parts[le16(buf[22:])] = int64(le32(buf[188:])) * isoSector
		case 6: // logical volume descriptor
			if le32(buf[212:]) != isoSector {
				return nil, errors.New("unsupported UDF block size")
			}
			fsdLbn = le32(buf[252:])
			haveLVD = true
			if le32(buf[268:]) >= 1 {
				m := buf[440:]
				switch m[0] {
				case 1:
					mapPart = le16(m[4:])
				case 2:
					id := string(m[5:28])
					if strings.Contains(id, "Metadata") || strings.Contains(id, "Virtual") {
						return nil, errors.New("UDF metadata/virtual partitions are not supported")
					}
					mapPart = le16(m[38:]) // sparable: plain partition for read-only media
				}
			}
		case 8:
			s = int64(vdsLen) // terminator
		}
	}
	start, ok := parts[mapPart]
	if !ok || !haveLVD {
		return nil, errors.New("UDF partition not found")
	}
	if _, err := f.ReadAt(buf, start+int64(fsdLbn)*isoSector); err != nil || le16(buf) != 256 {
		return nil, errors.New("UDF file set descriptor not found")
	}
	return &udfFS{f: f, partStart: start, root: le32(buf[404:]), cache: map[uint32][]isoEntry{}}, nil
}

func (u *udfFS) load(lbn uint32) (*udfFile, error) {
	buf := make([]byte, isoSector)
	if _, err := u.f.ReadAt(buf, u.partStart+int64(lbn)*isoSector); err != nil {
		return nil, err
	}
	var lea, lad, adOff int
	switch le16(buf) {
	case 261: // file entry
		lea, lad, adOff = int(le32(buf[168:])), int(le32(buf[172:])), 176
	case 266: // extended file entry
		lea, lad, adOff = int(le32(buf[208:])), int(le32(buf[212:])), 216
	default:
		return nil, errors.New("not a UDF file entry")
	}
	f := &udfFile{size: int64(le64(buf[56:])), dir: buf[27] == 4}
	start := adOff + lea
	end := start + lad
	if end > len(buf) {
		end = len(buf)
	}
	if start < 0 || start > end {
		return nil, errors.New("bad UDF file entry")
	}
	ads := buf[start:end]
	switch le16(buf[34:]) & 7 {
	case 3: // data embedded in the entry
		f.inline = ads
		if int64(len(f.inline)) > f.size {
			f.inline = f.inline[:f.size]
		}
	case 0:
		f.extents = u.parseADs(ads, false)
	case 1:
		f.extents = u.parseADs(ads, true)
	default:
		return nil, errors.New("unsupported UDF allocation type")
	}
	return f, nil
}

// parseADs turns short/long allocation descriptors into extents, following
// continuation blocks.
func (u *udfFS) parseADs(ads []byte, long bool) []udfExtent {
	step := 8
	if long {
		step = 16
	}
	var out []udfExtent
	var off int64
	for depth := 0; depth < 64; depth++ {
		var next []byte
		for i := 0; i+step <= len(ads); i += step {
			w := le32(ads[i:])
			n, typ, pos := int64(w&0x3FFFFFFF), w>>30, le32(ads[i+4:])
			if n == 0 {
				break
			}
			if typ == 3 { // continuation: more descriptors live in another block
				if n > 1<<20 {
					n = 1 << 20
				}
				blk := make([]byte, n)
				if _, err := u.f.ReadAt(blk, u.partStart+int64(pos)*isoSector); err == nil && len(blk) >= 24 && le16(blk) == 258 {
					l := int(le32(blk[20:]))
					if 24+l <= len(blk) {
						next = blk[24 : 24+l]
					}
				}
				continue
			}
			abs := u.partStart + int64(pos)*isoSector
			if typ != 0 { // allocated-but-unrecorded or unallocated: sparse
				abs = -1
			}
			out = append(out, udfExtent{off: off, abs: abs, size: n})
			off += n
		}
		if next == nil {
			break
		}
		ads = next
	}
	return out
}

func (u *udfFS) content(f *udfFile) []byte {
	if f.inline != nil || len(f.extents) == 0 {
		return f.inline
	}
	if f.size > 64<<20 {
		return nil
	}
	r := &udfReader{f: u.f, ext: f.extents, size: f.size}
	b := make([]byte, f.size)
	n, _ := r.ReadAt(b, 0)
	return b[:n]
}

func decodeDString(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	switch b[0] {
	case 8:
		return string(b[1:])
	case 16:
		var u []uint16
		for i := 1; i+1 < len(b); i += 2 {
			u = append(u, uint16(b[i])<<8|uint16(b[i+1]))
		}
		return string(utf16.Decode(u))
	}
	return ""
}

func (u *udfFS) readDir(lbn uint32) []isoEntry {
	u.mu.Lock()
	if c, ok := u.cache[lbn]; ok {
		u.mu.Unlock()
		return c
	}
	u.mu.Unlock()
	d, err := u.load(lbn)
	if err != nil || !d.dir {
		return nil
	}
	data := u.content(d)
	var out []isoEntry
	for pos := 0; pos+38 <= len(data); {
		if le16(data[pos:]) != 257 {
			break
		}
		chr, lfi, liu := data[pos+18], int(data[pos+19]), int(le16(data[pos+36:]))
		n := 38 + liu + lfi
		if pos+n > len(data) {
			break
		}
		if chr&0x0C == 0 && lfi > 0 { // not parent, not deleted
			e := isoEntry{name: decodeDString(data[pos+38+liu : pos+n]), dir: chr&2 != 0, u: &udfNode{lbn: le32(data[pos+24:])}}
			if cf, err := u.load(e.u.lbn); err == nil {
				e.usize = cf.size
			}
			out = append(out, e)
		}
		pos += (n + 3) &^ 3
	}
	u.mu.Lock()
	u.cache[lbn] = out
	u.mu.Unlock()
	return out
}

func (u *udfFS) lookup(p string) (isoEntry, bool) {
	cur := isoEntry{dir: true, u: &udfNode{lbn: u.root}}
	for _, part := range strings.Split(strings.Trim(p, "/"), "/") {
		if part == "" || part == "." {
			continue
		}
		if !cur.dir {
			return isoEntry{}, false
		}
		found := false
		for _, e := range u.readDir(cur.u.lbn) {
			if strings.EqualFold(e.name, part) {
				cur, found = e, true
				break
			}
		}
		if !found {
			return isoEntry{}, false
		}
	}
	return cur, true
}

func (u *udfFS) reader(e isoEntry) (fileReader, error) {
	f, err := u.load(e.u.lbn)
	if err != nil {
		return nil, err
	}
	if f.inline != nil {
		return bytes.NewReader(f.inline), nil
	}
	return &udfReader{f: u.f, ext: f.extents, size: f.size}, nil
}

// udfReader presents the extents of one file as a continuous, seekable stream.
type udfReader struct {
	f    *os.File
	ext  []udfExtent
	size int64
	pos  int64
}

func (r *udfReader) ReadAt(p []byte, off int64) (int, error) {
	n := 0
	for n < len(p) && off < r.size {
		i := sort.Search(len(r.ext), func(i int) bool { return r.ext[i].off+r.ext[i].size > off })
		if i == len(r.ext) {
			break
		}
		e := r.ext[i]
		in := off - e.off
		chunk := int64(len(p) - n)
		if left := e.size - in; left < chunk {
			chunk = left
		}
		if left := r.size - off; left < chunk {
			chunk = left
		}
		if e.abs < 0 {
			for k := int64(0); k < chunk; k++ {
				p[n+int(k)] = 0
			}
		} else if m, err := r.f.ReadAt(p[n:n+int(chunk)], e.abs+in); err != nil && int64(m) < chunk {
			return n + m, err
		}
		n += int(chunk)
		off += chunk
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (r *udfReader) Read(p []byte) (int, error) {
	n, err := r.ReadAt(p, r.pos)
	r.pos += int64(n)
	if n > 0 && err == io.EOF {
		err = nil
	}
	return n, err
}

func (r *udfReader) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		off += r.pos
	case io.SeekEnd:
		off += r.size
	}
	if off < 0 {
		return 0, errors.New("negative seek")
	}
	r.pos = off
	return off, nil
}
