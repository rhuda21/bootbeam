package main

import (
	"errors"
	"fmt"
	"io"
	"strings"
)

// Just enough of NTFS to replace the contents of an existing file on the disk
// of a computer that is switched off, such as Windows\System32\config\SYSTEM.
// It never creates or deletes files.

var (
	errNTFSBitLocker = errors.New("this disk is encrypted with BitLocker; turn BitLocker off in Windows first")
	errNTFSUnclean   = errors.New("Windows on this disk was not shut down normally; start it on the computer where it works, choose Restart and switch it off when the restart begins")
	errNoWindows     = errors.New("no Windows installation was found on this disk")
)

type ntfsDisk interface {
	io.ReaderAt
	io.WriterAt
}

type ntfsRun struct{ vcn, lcn, length int64 } // lcn is -1 for a hole

type ntfsVolume struct {
	d        ntfsDisk
	base     int64 // start of the partition
	sector   int64
	cluster  int64
	recSize  int64
	clusters int64
	mft      []ntfsRun
}

type ntfsAttr struct {
	off      int // position in the record
	typ      uint32
	name     string
	resident bool
	value    []byte // a resident value
	flags    uint16
	runs     []ntfsRun
	startVCN int64
	alloc    int64
	size     int64
	inited   int64
}

const (
	ntfsAttrList   = 0x20
	ntfsVolumeInfo = 0x70
	ntfsData       = 0x80
	ntfsIndexRoot  = 0x90
	ntfsIndexAlloc = 0xa0
)

func ntfsGuard(err *error) {
	switch r := recover().(type) {
	case nil:
	case error:
		*err = fmt.Errorf("the Windows partition could not be read: %w", r)
	default:
		*err = fmt.Errorf("the Windows partition could not be read: %v", r)
	}
}

// diskPartitions returns the start of every partition of an MBR or GPT disk.
func diskPartitions(d io.ReaderAt) ([]int64, error) {
	head := make([]byte, 1024)
	if _, err := d.ReadAt(head, 0); err != nil {
		return nil, err
	}
	var out []int64
	if string(head[512:520]) == "EFI PART" {
		start := int64(regLE.Uint64(head[512+72:])) * 512
		count, size := int(regLE.Uint32(head[512+80:])), int(regLE.Uint32(head[512+84:]))
		if count > 1024 || size < 128 || size > 4096 {
			return nil, errors.New("damaged partition table")
		}
		table := make([]byte, count*size)
		if _, err := d.ReadAt(table, start); err != nil {
			return nil, err
		}
		for i := 0; i < count; i++ {
			e := table[i*size:]
			if first := int64(regLE.Uint64(e[32:])); first > 0 && string(e[:16]) != string(make([]byte, 16)) {
				out = append(out, first*512)
			}
		}
		return out, nil
	}
	if head[510] != 0x55 || head[511] != 0xaa {
		return nil, errNoWindows
	}
	for i := 0; i < 4; i++ {
		e := head[446+16*i:]
		if first := int64(regLE.Uint32(e[8:])); e[4] != 0 && first > 0 {
			out = append(out, first*512)
		}
	}
	return out, nil
}

// openWindowsVolume finds the partition holding Windows. Every other partition
// is skipped, including the small recovery and "System Reserved" ones.
func openWindowsVolume(d ntfsDisk) (*ntfsVolume, error) {
	parts, err := diskPartitions(d)
	if err != nil {
		return nil, err
	}
	found := errNoWindows
	for _, base := range parts {
		boot := make([]byte, 512)
		if _, err := d.ReadAt(boot, base); err != nil {
			continue
		}
		if string(boot[3:11]) == "-FVE-FS-" {
			found = errNTFSBitLocker
			continue
		}
		if string(boot[3:11]) != "NTFS    " {
			continue
		}
		v, err := openNTFS(d, base, boot)
		if err != nil {
			found = err
			continue
		}
		if _, err := v.lookup(`Windows\System32\config\SYSTEM`); err == nil {
			return v, nil
		}
	}
	return nil, found
}

func openNTFS(d ntfsDisk, base int64, boot []byte) (v *ntfsVolume, err error) {
	defer ntfsGuard(&err)
	v = &ntfsVolume{d: d, base: base, sector: int64(regLE.Uint16(boot[11:]))}
	per := int64(boot[13])
	if per > 0x80 {
		per = 1 << (256 - per)
	}
	v.cluster = v.sector * per
	if v.sector < 512 || v.cluster == 0 || v.cluster > 2<<20 {
		return nil, errors.New("damaged NTFS boot sector")
	}
	v.clusters = int64(regLE.Uint64(boot[40:])) / per
	if n := int8(boot[64]); n < 0 {
		v.recSize = 1 << -n
	} else {
		v.recSize = int64(n) * v.cluster
	}
	if v.recSize < 512 || v.recSize > 64<<10 {
		return nil, errors.New("damaged NTFS boot sector")
	}
	// The first record of the MFT describes the MFT itself.
	v.mft = []ntfsRun{{0, int64(regLE.Uint64(boot[48:])), (v.recSize*16 + v.cluster - 1) / v.cluster}}
	runs, _, _, err := v.stream(0, ntfsData, "")
	if err != nil {
		return nil, err
	}
	v.mft = runs
	return v, nil
}

func (v *ntfsVolume) rw(runs []ntfsRun, b []byte, off int64, write bool) error {
	for len(b) > 0 {
		vcn := off / v.cluster
		var run *ntfsRun
		for i := range runs {
			if vcn >= runs[i].vcn && vcn < runs[i].vcn+runs[i].length {
				run = &runs[i]
			}
		}
		if run == nil {
			return io.ErrUnexpectedEOF
		}
		n := min(int64(len(b)), (run.vcn+run.length)*v.cluster-off)
		at := v.base + run.lcn*v.cluster + off - run.vcn*v.cluster
		var err error
		switch {
		case run.lcn < 0 && write:
			return errors.New("unexpected hole in a file")
		case run.lcn < 0:
			for i := range b[:n] {
				b[i] = 0
			}
		case write:
			_, err = v.d.WriteAt(b[:n], at)
		default:
			_, err = v.d.ReadAt(b[:n], at)
		}
		if err != nil {
			return err
		}
		b, off = b[n:], off+n
	}
	return nil
}

// fixup checks and removes the update sequence of a record; seal puts a new
// one back before the record is written.
func (v *ntfsVolume) fixup(b []byte, magic string) error {
	if string(b[:4]) != magic {
		return fmt.Errorf("damaged %s record", magic)
	}
	usa, n := int(regLE.Uint16(b[4:])), int(regLE.Uint16(b[6:]))
	if n < 2 || (n-1)*512 > len(b) || usa+2*n > len(b) {
		return fmt.Errorf("damaged %s record", magic)
	}
	for i := 1; i < n; i++ {
		end := b[i*512-2 : i*512]
		if end[0] != b[usa] || end[1] != b[usa+1] {
			return fmt.Errorf("incomplete %s record", magic)
		}
		copy(end, b[usa+2*i:usa+2*i+2])
	}
	return nil
}

func (v *ntfsVolume) seal(b []byte) {
	usa, n := int(regLE.Uint16(b[4:])), int(regLE.Uint16(b[6:]))
	seq := regLE.Uint16(b[usa:]) + 1
	if seq == 0 || seq == 0xffff {
		seq = 1
	}
	regLE.PutUint16(b[usa:], seq)
	for i := 1; i < n; i++ {
		end := b[i*512-2 : i*512]
		copy(b[usa+2*i:usa+2*i+2], end)
		regLE.PutUint16(end, seq)
	}
}

func (v *ntfsVolume) record(n int64) ([]byte, error) {
	b := make([]byte, v.recSize)
	if err := v.rw(v.mft, b, n*v.recSize, false); err != nil {
		return nil, err
	}
	if err := v.fixup(b, "FILE"); err != nil {
		return nil, err
	}
	if regLE.Uint16(b[22:])&1 == 0 {
		return nil, errors.New("file record is not in use")
	}
	return b, nil
}

func (v *ntfsVolume) writeRecord(n int64, b []byte) error {
	b = append([]byte(nil), b...)
	v.seal(b)
	return v.rw(v.mft, b, n*v.recSize, true)
}

func ntfsAttrs(rec []byte) []ntfsAttr {
	var out []ntfsAttr
	for p := int(regLE.Uint16(rec[20:])); p+8 <= len(rec); {
		typ, size := regLE.Uint32(rec[p:]), int(regLE.Uint32(rec[p+4:]))
		if typ == 0xffffffff {
			break
		}
		if size < 24 || p+size > len(rec) {
			panic("damaged file record")
		}
		b := rec[p : p+size]
		a := ntfsAttr{off: p, typ: typ, resident: b[8] == 0, flags: regLE.Uint16(b[12:])}
		if n := int(b[9]); n > 0 {
			at := int(regLE.Uint16(b[10:]))
			a.name = fromUTF16LE(b[at : at+2*n])
		}
		if a.resident {
			at := int(regLE.Uint16(b[20:]))
			a.value = b[at : at+int(regLE.Uint32(b[16:]))]
			a.size = int64(len(a.value))
		} else {
			a.startVCN = int64(regLE.Uint64(b[16:]))
			if a.startVCN == 0 {
				a.alloc, a.size, a.inited = int64(regLE.Uint64(b[40:])), int64(regLE.Uint64(b[48:])), int64(regLE.Uint64(b[56:]))
			}
			a.runs, _ = ntfsRuns(b[regLE.Uint16(b[32:]):], a.startVCN)
		}
		out = append(out, a)
		p += size
	}
	return out
}

// ntfsRuns decodes a list of cluster runs and returns its length in bytes,
// without the closing zero.
func ntfsRuns(b []byte, vcn int64) ([]ntfsRun, int) {
	var out []ntfsRun
	lcn := int64(0)
	p := 0
	num := func(n int, signed bool) int64 {
		var x int64
		for i := 0; i < n; i++ {
			x |= int64(b[p+i]) << (8 * i)
		}
		if signed && n > 0 && n < 8 && b[p+n-1]&0x80 != 0 {
			x |= -1 << (8 * n)
		}
		p += n
		return x
	}
	for b[p] != 0 {
		ln, on := int(b[p]&15), int(b[p]>>4)
		p++
		if ln == 0 || ln > 8 || on > 8 {
			panic("damaged run list")
		}
		r := ntfsRun{vcn: vcn, lcn: -1, length: num(ln, false)}
		if r.length <= 0 {
			panic("damaged run list")
		}
		if on > 0 {
			lcn += num(on, true)
			r.lcn = lcn
		}
		out = append(out, r)
		vcn += r.length
	}
	return out, p
}

type ntfsPart struct {
	rec int64
	a   ntfsAttr
}

// parts returns the pieces of one attribute, which can be spread over several
// file records.
func (v *ntfsVolume) parts(file int64, typ uint32, name string) ([]ntfsPart, error) {
	rec, err := v.record(file)
	if err != nil {
		return nil, err
	}
	records := []int64{file}
	for _, a := range ntfsAttrs(rec) {
		if a.typ != ntfsAttrList {
			continue
		}
		list := a.value
		if !a.resident {
			list = make([]byte, a.size)
			if err := v.rw(a.runs, list, 0, false); err != nil {
				return nil, err
			}
		}
		for p := 0; p+26 <= len(list); {
			size := int(regLE.Uint16(list[p+4:]))
			if size < 26 {
				break
			}
			ref := int64(regLE.Uint64(list[p+16:]) & (1<<48 - 1))
			known := false
			for _, r := range records {
				known = known || r == ref
			}
			if !known && regLE.Uint32(list[p:]) == typ {
				records = append(records, ref)
			}
			p += size
		}
	}
	var out []ntfsPart
	for _, r := range records {
		if r != file {
			if rec, err = v.record(r); err != nil {
				return nil, err
			}
		}
		for _, a := range ntfsAttrs(rec) {
			if a.typ == typ && a.name == name {
				out = append(out, ntfsPart{r, a})
			}
		}
	}
	for i := range out { // few pieces; sort by position in the file
		for j := i; j > 0 && out[j].a.startVCN < out[j-1].a.startVCN; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	if len(out) == 0 {
		return nil, errors.New("file has no such data")
	}
	return out, nil
}

// stream returns the runs, or the resident value, and the size of an attribute.
func (v *ntfsVolume) stream(file int64, typ uint32, name string) ([]ntfsRun, []byte, int64, error) {
	parts, err := v.parts(file, typ, name)
	if err != nil {
		return nil, nil, 0, err
	}
	if parts[0].a.flags&0xc001 != 0 {
		return nil, nil, 0, errors.New("the file is compressed or encrypted")
	}
	if parts[0].a.resident {
		return nil, parts[0].a.value, parts[0].a.size, nil
	}
	var runs []ntfsRun
	for _, p := range parts {
		runs = append(runs, p.a.runs...)
	}
	return runs, nil, parts[0].a.size, nil
}

func (v *ntfsVolume) readData(file int64) ([]byte, error) {
	runs, value, size, err := v.stream(file, ntfsData, "")
	if err != nil {
		return nil, err
	}
	if runs == nil {
		return append([]byte(nil), value...), nil
	}
	if size > 1<<30 {
		return nil, errors.New("the file is too large")
	}
	b := make([]byte, size)
	return b, v.rw(runs, b, 0, false)
}

// scanDir calls fn with every name in a directory until fn returns false.
func (v *ntfsVolume) scanDir(dir int64, fn func(name string, ref int64) bool) error {
	_, root, _, err := v.stream(dir, ntfsIndexRoot, "$I30")
	if err != nil {
		return err
	}
	blockSize := int64(regLE.Uint32(root[8:]))
	var runs []ntfsRun
	unit := v.cluster
	if blockSize < v.cluster {
		unit = 512
	}
	seen := map[int64]bool{}
	var walk func(node []byte) (bool, error)
	walk = func(node []byte) (bool, error) { // node starts at the index header
		for p := int(regLE.Uint32(node)); ; {
			size, flags := int(regLE.Uint16(node[p+8:])), regLE.Uint16(node[p+12:])
			if size < 16 || p+size > len(node) {
				return false, errors.New("damaged directory")
			}
			if flags&1 != 0 {
				vcn := int64(regLE.Uint64(node[p+size-8:]))
				if seen[vcn] {
					return false, errors.New("damaged directory")
				}
				seen[vcn] = true
				if runs == nil {
					if runs, _, _, err = v.stream(dir, ntfsIndexAlloc, "$I30"); err != nil {
						return false, err
					}
				}
				b := make([]byte, blockSize)
				if err := v.rw(runs, b, vcn*unit, false); err != nil {
					return false, err
				}
				if err := v.fixup(b, "INDX"); err != nil {
					return false, err
				}
				if more, err := walk(b[24:]); !more || err != nil {
					return false, err
				}
			}
			if flags&2 != 0 {
				return true, nil
			}
			e := node[p+16 : p+size]
			name := fromUTF16LE(e[66 : 66+2*int(e[64])])
			if !fn(name, int64(regLE.Uint64(node[p:])&(1<<48-1))) {
				return false, nil
			}
			p += size
		}
	}
	_, err = walk(root[16:])
	return err
}

// lookup returns the file record of a path from the root of the partition.
func (v *ntfsVolume) lookup(path string) (ref int64, err error) {
	defer ntfsGuard(&err)
	ref = 5 // the root directory
	for _, part := range strings.Split(path, `\`) {
		next := int64(-1)
		if err := v.scanDir(ref, func(name string, r int64) bool {
			if strings.EqualFold(name, part) {
				next = r
			}
			return next < 0
		}); err != nil {
			return 0, err
		}
		if next < 0 {
			return 0, fmt.Errorf("%s was not found", path)
		}
		ref = next
	}
	return ref, nil
}

func (v *ntfsVolume) names(path string) (out []string, err error) {
	ref, err := v.lookup(path)
	if err != nil {
		return nil, err
	}
	defer ntfsGuard(&err)
	err = v.scanDir(ref, func(name string, _ int64) bool {
		out = append(out, name)
		return true
	})
	return out, err
}

func (v *ntfsVolume) readFile(path string) (b []byte, err error) {
	ref, err := v.lookup(path)
	if err != nil {
		return nil, err
	}
	defer ntfsGuard(&err)
	return v.readData(ref)
}

// checkClean reports errNTFSUnclean for a partition with an open log. Windows
// redoes logged changes to the file system's own records at the next start, so
// those must not be changed; the contents of files are not logged. Vista always
// leaves the log open when it runs from a network disk.
func (v *ntfsVolume) checkClean() (err error) {
	defer ntfsGuard(&err)
	if head, err := v.readHead(`hiberfil.sys`, 4); err == nil && strings.EqualFold(string(head), "hibr") {
		return errors.New("Windows on this disk is hibernated; start it and shut it down normally first")
	}
	_, info, _, err := v.stream(3, ntfsVolumeInfo, "")
	if err != nil {
		return err
	}
	if len(info) >= 12 && regLE.Uint16(info[10:])&1 != 0 {
		return errNTFSUnclean
	}
	runs, _, size, err := v.stream(2, ntfsData, "")
	if err != nil {
		return err
	}
	var best []byte // the newer of the two restart pages
	var newest uint64
	for page := int64(0); page < 2 && (page+1)*4096 <= size; page++ {
		b := make([]byte, 4096)
		if err := v.rw(runs, b, page*4096, false); err != nil {
			return err
		}
		if string(b[:4]) == "\xff\xff\xff\xff" {
			continue // an empty log
		}
		if v.fixup(b, "RSTR") != nil {
			continue
		}
		at := int(regLE.Uint16(b[24:]))
		if at+48 > len(b) {
			continue
		}
		if lsn := regLE.Uint64(b[at:]); best == nil || lsn > newest {
			best, newest = b[at:], lsn
		}
	}
	// No client in use, or the "volume is clean" flag.
	if best != nil && regLE.Uint16(best[12:]) != 0xffff && regLE.Uint16(best[14:])&2 == 0 {
		return errNTFSUnclean
	}
	return nil
}

func (v *ntfsVolume) readHead(path string, n int) ([]byte, error) {
	ref, err := v.lookup(path)
	if err != nil {
		return nil, err
	}
	runs, value, size, err := v.stream(ref, ntfsData, "")
	if err != nil {
		return nil, err
	}
	if size < int64(n) {
		return nil, io.ErrUnexpectedEOF
	}
	if runs == nil {
		return value[:n], nil
	}
	b := make([]byte, n)
	return b, v.rw(runs, b, 0, false)
}

// overwriteFile writes over the start of a file without changing any record of
// the file system. It reports false when the data does not fit.
func (v *ntfsVolume) overwriteFile(path string, data []byte) (ok bool, err error) {
	ref, err := v.lookup(path)
	if err != nil {
		return false, err
	}
	defer ntfsGuard(&err)
	runs, value, size, err := v.stream(ref, ntfsData, "")
	if err != nil || value != nil || int64(len(data)) > size {
		return false, err
	}
	for _, r := range runs {
		if r.lcn < 0 {
			return false, errors.New("the file cannot be replaced")
		}
	}
	return true, v.rw(runs, data, 0, true)
}

// replaceFile writes new contents, at least as long as the old ones, into an
// existing file. Space for a longer file is claimed first, and the record that
// makes it visible is written last.
func (v *ntfsVolume) replaceFile(path string, data []byte) (err error) {
	ref, err := v.lookup(path)
	if err != nil {
		return err
	}
	defer ntfsGuard(&err)
	runs, value, size, err := v.stream(ref, ntfsData, "")
	if err != nil {
		return err
	}
	if value != nil || int64(len(data)) < size {
		return errors.New("the file cannot be replaced")
	}
	parts, err := v.parts(ref, ntfsData, "")
	if err != nil {
		return err
	}
	have := int64(0)
	for _, r := range runs {
		have += r.length
	}
	need := (int64(len(data)) + v.cluster - 1) / v.cluster
	var added *ntfsRun
	if need > have {
		lcn, err := v.claim(need-have, runs[len(runs)-1])
		if err != nil {
			return err
		}
		added = &ntfsRun{have, lcn, need - have}
		runs = append(runs, *added)
	}
	padded := append([]byte(nil), data...)
	if tail := int64(len(data)) % v.cluster; tail != 0 {
		padded = append(padded, make([]byte, v.cluster-tail)...)
	}
	if err := v.rw(runs, padded, 0, true); err != nil {
		return err
	}
	if added != nil {
		if err := v.appendRun(parts[len(parts)-1], *added); err != nil {
			return err
		}
	}
	rec, err := v.record(parts[0].rec)
	if err != nil {
		return err
	}
	b := rec[parts[0].a.off:]
	regLE.PutUint64(b[40:], uint64(max(have, need)*v.cluster))
	regLE.PutUint64(b[48:], uint64(len(data)))
	regLE.PutUint64(b[56:], uint64(len(data)))
	return v.writeRecord(parts[0].rec, rec)
}

// claim marks n free clusters in a row as used, right behind the file when
// possible, and returns the first.
func (v *ntfsVolume) claim(n int64, last ntfsRun) (int64, error) {
	runs, _, size, err := v.stream(6, ntfsData, "") // $Bitmap
	if err != nil {
		return 0, err
	}
	bits := make([]byte, size)
	if err := v.rw(runs, bits, 0, false); err != nil {
		return 0, err
	}
	end := min(v.clusters, size*8)
	fits := func(at int64) bool {
		for i := at; i < at+n; i++ {
			if i >= end || bits[i/8]&(1<<(i%8)) != 0 {
				return false
			}
		}
		return true
	}
	at := last.lcn + last.length
	if last.lcn < 0 || !fits(at) {
		// Start in the middle: the space behind the MFT is kept for the MFT.
		found := false
		for i, free := int64(0), int64(0); i < end; i++ {
			c := (end/2 + i) % end
			if c == 0 {
				free = 0
			}
			if bits[c/8]&(1<<(c%8)) != 0 {
				free = 0
			} else if free++; free == n {
				at, found = c-n+1, true
				break
			}
		}
		if !found {
			return 0, errors.New("the Windows partition is full")
		}
	}
	for i := at; i < at+n; i++ {
		bits[i/8] |= 1 << (i % 8)
	}
	first, stop := at/8, (at+n-1)/8+1
	return at, v.rw(runs, bits[first:stop], first, true)
}

// appendRun adds a run of clusters to the end of an attribute.
func (v *ntfsVolume) appendRun(p ntfsPart, run ntfsRun) error {
	rec, err := v.record(p.rec)
	if err != nil {
		return err
	}
	attr := rec[p.a.off:]
	size := int(regLE.Uint32(attr[4:]))
	at := int(regLE.Uint16(attr[32:]))
	old, used := ntfsRuns(attr[at:size], p.a.startVCN)
	var lcn int64
	for _, r := range old {
		if r.lcn >= 0 {
			lcn = r.lcn
		}
	}
	list := append([]byte(nil), attr[at:at+used]...)
	if last := old[len(old)-1]; last.lcn >= 0 && last.lcn+last.length == run.lcn {
		// Directly behind the file: make the last run longer instead.
		list = nil
		lcn = 0
		old[len(old)-1].length += run.length
		for _, r := range old {
			list, lcn = ntfsPutRun(list, r, lcn)
		}
	} else {
		list, _ = ntfsPutRun(list, run, lcn)
	}
	list = append(list, 0)
	want := (at + len(list) + 7) &^ 7
	if want > size {
		inUse := int(regLE.Uint32(rec[24:]))
		if inUse+want-size > len(rec) {
			return errors.New("the file is too fragmented to grow")
		}
		copy(rec[p.a.off+want:], append([]byte(nil), rec[p.a.off+size:inUse]...))
		regLE.PutUint32(rec[24:], uint32(inUse+want-size))
		attr = rec[p.a.off:]
		regLE.PutUint32(attr[4:], uint32(want))
		size = want
	}
	for i := at; i < size; i++ {
		attr[i] = 0
	}
	copy(attr[at:], list)
	regLE.PutUint64(attr[24:], uint64(run.vcn+run.length-1))
	return v.writeRecord(p.rec, rec)
}

func ntfsPutRun(list []byte, r ntfsRun, prev int64) ([]byte, int64) {
	num := func(x int64) []byte {
		var b []byte
		for {
			b = append(b, byte(x))
			top := byte(x) & 0x80
			if x >>= 8; x == 0 && top == 0 || x == -1 && top != 0 {
				return b
			}
		}
	}
	length := num(r.length)
	if r.lcn < 0 {
		return append(append(list, byte(len(length))), length...), prev
	}
	delta := num(r.lcn - prev)
	list = append(append(list, byte(len(length)|len(delta)<<4)), length...)
	return append(list, delta...), r.lcn
}
