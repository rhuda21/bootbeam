package main

// Reading and writing Microsoft cabinet (.CAB) files. Bootbeam reads the
// compressed driver files on Windows 2000/XP/2003 media (DRIVER.CAB, SP*.CAB,
// *.in_, *.sy_) and packs the network and storage drivers it finds into one
// small cabinet that Windows PE can unpack with its own expand.exe.

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
)

const cabHeaderSize = 36

// errCabStop is returned internally when a caller has all the files it asked
// for and does not need the rest of the folder.
var errCabStop = errors.New("cab: stop")

type cabArchive struct {
	r               io.ReaderAt
	cbFolderReserve int
	cbDataReserve   int
	folders         []cabFolder
	files           []cabFileInfo
}

type cabFolder struct {
	coffStart uint32
	cData     uint16
	compType  uint16
}

type cabFileInfo struct {
	Name   string
	Folder int
	Offset uint32
	Size   uint32
}

type cabBlock struct {
	off    int64
	size   int
	uncomp int
}

// cabEntry is one file extracted from a cabinet.
type cabEntry struct {
	Name string
	Data []byte
}

func cabReadFull(r io.ReaderAt, p []byte, off int64) error {
	n, err := r.ReadAt(p, off)
	if n == len(p) {
		return nil
	}
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	return err
}

// openCab parses a cabinet's header, folders and file list.
func openCab(r io.ReaderAt) (*cabArchive, error) {
	hdr := make([]byte, cabHeaderSize)
	if err := cabReadFull(r, hdr, 0); err != nil {
		return nil, fmt.Errorf("cab: cannot read header: %w", err)
	}
	if string(hdr[0:4]) != "MSCF" {
		return nil, errors.New("cab: not a cabinet file")
	}
	cbCabinet := binary.LittleEndian.Uint32(hdr[8:])
	coffFiles := binary.LittleEndian.Uint32(hdr[16:])
	cFolders := int(binary.LittleEndian.Uint16(hdr[26:]))
	cFiles := int(binary.LittleEndian.Uint16(hdr[28:]))
	flags := binary.LittleEndian.Uint16(hdr[30:])
	c := &cabArchive{r: r}
	off := int64(cabHeaderSize)
	if flags&0x0004 != 0 {
		rb := make([]byte, 4)
		if err := cabReadFull(r, rb, off); err != nil {
			return nil, fmt.Errorf("cab: cannot read reserved header: %w", err)
		}
		cbHdrReserve := int(binary.LittleEndian.Uint16(rb[0:]))
		c.cbFolderReserve = int(rb[2])
		c.cbDataReserve = int(rb[3])
		off += 4 + int64(cbHdrReserve)
	}
	if cFolders < 0 || cFolders > 4096 || cFiles < 0 || cFiles > 65535 {
		return nil, errors.New("cab: invalid folder or file count")
	}
	c.folders = make([]cabFolder, cFolders)
	fb := make([]byte, 8)
	for i := range c.folders {
		if err := cabReadFull(r, fb, off); err != nil {
			return nil, fmt.Errorf("cab: cannot read folder table: %w", err)
		}
		c.folders[i] = cabFolder{
			coffStart: binary.LittleEndian.Uint32(fb[0:]),
			cData:     binary.LittleEndian.Uint16(fb[4:]),
			compType:  binary.LittleEndian.Uint16(fb[6:]),
		}
		off += 8 + int64(c.cbFolderReserve)
	}
	// The file table sits between coffFiles and the first folder's data, so
	// the whole table is one read.
	tableEnd := int64(cbCabinet)
	for _, f := range c.folders {
		if int64(f.coffStart) < tableEnd {
			tableEnd = int64(f.coffStart)
		}
	}
	tableLen := tableEnd - int64(coffFiles)
	if tableLen <= 0 || tableLen > 32<<20 {
		return nil, errors.New("cab: file table is out of range")
	}
	tab := make([]byte, tableLen)
	if err := cabReadFull(r, tab, int64(coffFiles)); err != nil {
		return nil, fmt.Errorf("cab: cannot read file table: %w", err)
	}
	c.files = make([]cabFileInfo, 0, cFiles)
	pos := 0
	for i := 0; i < cFiles; i++ {
		if pos+16 > len(tab) {
			return nil, errors.New("cab: file table is truncated")
		}
		f := cabFileInfo{
			Size:   binary.LittleEndian.Uint32(tab[pos:]),
			Offset: binary.LittleEndian.Uint32(tab[pos+4:]),
			Folder: int(binary.LittleEndian.Uint16(tab[pos+8:])),
		}
		pos += 16
		end := bytes.IndexByte(tab[pos:], 0)
		if end < 0 {
			return nil, errors.New("cab: unterminated file name")
		}
		f.Name = string(tab[pos : pos+end])
		pos += end + 1
		if f.Folder < 0 || f.Folder >= len(c.folders) {
			return nil, errors.New("cab: file refers to a missing folder")
		}
		c.files = append(c.files, f)
	}
	return c, nil
}

// folderBlocks scans a folder's CFDATA headers so its compressed payload can
// be read as one stream. It also returns the folder's uncompressed size.
func (c *cabArchive) folderBlocks(idx int) ([]cabBlock, int64, error) {
	if idx < 0 || idx >= len(c.folders) {
		return nil, 0, errors.New("cab: folder out of range")
	}
	f := c.folders[idx]
	blocks := make([]cabBlock, 0, f.cData)
	off := int64(f.coffStart)
	var total int64
	hb := make([]byte, 8)
	for i := 0; i < int(f.cData); i++ {
		if err := cabReadFull(c.r, hb, off); err != nil {
			return nil, 0, fmt.Errorf("cab: cannot read block header: %w", err)
		}
		cbData := int(binary.LittleEndian.Uint16(hb[4:]))
		cbUncomp := int(binary.LittleEndian.Uint16(hb[6:]))
		dataOff := off + 8 + int64(c.cbDataReserve)
		blocks = append(blocks, cabBlock{off: dataOff, size: cbData, uncomp: cbUncomp})
		total += int64(cbUncomp)
		off = dataOff + int64(cbData)
	}
	return blocks, total, nil
}

// cabBlockStream presents the concatenated payloads of a folder's CFDATA
// blocks as one io.Reader, skipping the per-block headers.
type cabBlockStream struct {
	r      io.ReaderAt
	blocks []cabBlock
	idx    int
	off    int64
	remain int
}

func (s *cabBlockStream) Read(p []byte) (int, error) {
	for {
		if s.remain == 0 {
			if s.idx >= len(s.blocks) {
				return 0, io.EOF
			}
			b := s.blocks[s.idx]
			s.idx++
			if b.size == 0 {
				continue
			}
			s.off = b.off
			s.remain = b.size
		}
		n := len(p)
		if n > s.remain {
			n = s.remain
		}
		if n == 0 {
			return 0, nil
		}
		m, err := s.r.ReadAt(p[:n], s.off)
		s.off += int64(m)
		s.remain -= m
		if m > 0 {
			return m, nil
		}
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return 0, err
	}
}

// decodeFolder decodes folder idx and passes consecutive uncompressed chunks
// to emit. Decoding stops early when emit returns false.
func (c *cabArchive) decodeFolder(idx int, emit func(off int64, data []byte) bool) error {
	f := c.folders[idx]
	blocks, total, err := c.folderBlocks(idx)
	if err != nil {
		return err
	}
	stream := &cabBlockStream{r: c.r, blocks: blocks}
	switch f.compType & 0x000f {
	case 0: // stored
		var off int64
		buf := make([]byte, 32768)
		for {
			n, err := stream.Read(buf)
			if n > 0 {
				if !emit(off, buf[:n]) {
					return nil
				}
				off += int64(n)
			}
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
		}
	case 1: // MSZIP: independent raw deflate blocks carrying the previous 32 KB as dictionary
		var off int64
		dict := make([]byte, 0, 65536)
		raw := make([]byte, 0, 32768)
		for _, b := range blocks {
			var payload []byte
			if b.size <= 0 {
				continue
			}
			if cap(raw) < b.size {
				raw = make([]byte, b.size)
			}
			payload = raw[:b.size]
			if err := cabReadFull(c.r, payload, b.off); err != nil {
				return err
			}
			if len(payload) < 2 || payload[0] != 'C' || payload[1] != 'K' {
				return errors.New("cab: bad MSZIP block signature")
			}
			fr := flate.NewReaderDict(bytes.NewReader(payload[2:]), dict)
			out, err := io.ReadAll(io.LimitReader(fr, 1<<20))
			fr.Close()
			if err != nil {
				return fmt.Errorf("cab: MSZIP block: %w", err)
			}
			if len(out) > 0 {
				if !emit(off, out) {
					return nil
				}
				off += int64(len(out))
				dict = append(dict, out...)
				if len(dict) > 32768 {
					dict = append(dict[:0], dict[len(dict)-32768:]...)
				}
			}
		}
		return nil
	case 3: // LZX
		windowBits := int((f.compType >> 8) & 0x1f)
		dec, err := newLZXDecoder(stream, windowBits, int(total))
		if err != nil {
			return err
		}
		var off int64
		err = dec.run(func(frame []byte) error {
			if !emit(off, frame) {
				return errLZXStop
			}
			off += int64(len(frame))
			return nil
		})
		if err == errLZXStop {
			return nil
		}
		return err
	default:
		return fmt.Errorf("cab: unsupported compression type %d", f.compType&0x000f)
	}
}

// extract pulls the wanted files (lower-case names) out of the cabinet.
func (c *cabArchive) extract(wanted map[string]bool) (map[string]cabEntry, error) {
	type job struct {
		f      cabFileInfo
		key    string
		buf    []byte
		filled int
	}
	res := make(map[string]cabEntry, len(wanted))
	byFolder := map[int][]*job{}
	seen := map[string]bool{}
	for _, f := range c.files {
		key := strings.ToLower(f.Name)
		if !wanted[key] || seen[key] {
			continue
		}
		seen[key] = true
		j := &job{f: f, key: key, buf: make([]byte, f.Size)}
		byFolder[f.Folder] = append(byFolder[f.Folder], j)
	}
	for folder, jobs := range byFolder {
		sort.Slice(jobs, func(i, j int) bool { return jobs[i].f.Offset < jobs[j].f.Offset })
		remaining := 0
		for _, j := range jobs {
			if len(j.buf) > 0 {
				remaining++
			}
		}
		var decodeErr error
		if remaining > 0 {
			decodeErr = c.decodeFolder(folder, func(off int64, data []byte) bool {
				end := off + int64(len(data))
				for _, j := range jobs {
					if j.filled >= len(j.buf) {
						continue
					}
					start := int64(j.f.Offset)
					jend := start + int64(j.f.Size)
					if end <= start || off >= jend {
						continue
					}
					from, to := off, end
					if from < start {
						from = start
					}
					if to > jend {
						to = jend
					}
					copy(j.buf[from-start:to-start], data[from-off:to-off])
					j.filled += int(to - from)
					if j.filled >= len(j.buf) {
						remaining--
					}
				}
				return remaining > 0
			})
		}
		if decodeErr != nil {
			return nil, decodeErr
		}
		for _, j := range jobs {
			if j.filled < len(j.buf) {
				return nil, fmt.Errorf("cab: file %s is missing data", j.f.Name)
			}
			res[j.key] = cabEntry{Name: j.f.Name, Data: j.buf}
		}
	}
	return res, nil
}

// cabExtract reads the wanted files (lower-case names) from a cabinet.
func cabExtract(r io.ReaderAt, wanted map[string]bool) (map[string]cabEntry, error) {
	c, err := openCab(r)
	if err != nil {
		return nil, err
	}
	return c.extract(wanted)
}

// cabReadSingle reads the only file of a single-file cabinet such as the
// *.in_ and *.sy_ compressed files on Windows media.
func cabReadSingle(r io.ReaderAt) (cabEntry, error) {
	c, err := openCab(r)
	if err != nil {
		return cabEntry{}, err
	}
	if len(c.files) == 0 {
		return cabEntry{}, errors.New("cab: archive has no files")
	}
	key := strings.ToLower(c.files[0].Name)
	res, err := c.extract(map[string]bool{key: true})
	if err != nil {
		return cabEntry{}, err
	}
	e, ok := res[key]
	if !ok {
		return cabEntry{}, errors.New("cab: file could not be extracted")
	}
	return e, nil
}

// cabList returns the file names in a cabinet.
func cabList(r io.ReaderAt) ([]string, error) {
	c, err := openCab(r)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(c.files))
	for _, f := range c.files {
		names = append(names, f.Name)
	}
	return names, nil
}

// cabChecksum folds bytes into a CFDATA checksum: 32-bit little-endian words
// XORed together; a 1-3 byte tail becomes one more word with its first byte
// in the highest place.
func cabChecksum(p []byte, seed uint32) uint32 {
	sum := seed
	n := len(p) &^ 3
	for i := 0; i < n; i += 4 {
		sum ^= binary.LittleEndian.Uint32(p[i:])
	}
	var tail uint32
	switch len(p) & 3 {
	case 3:
		tail = uint32(p[n])<<16 | uint32(p[n+1])<<8 | uint32(p[n+2])
	case 2:
		tail = uint32(p[n])<<8 | uint32(p[n+1])
	case 1:
		tail = uint32(p[n])
	}
	return sum ^ tail
}

type cabWriteFile struct {
	Name string
	Data []byte
}

// buildStoreCab packs files into one uncompressed cabinet with a single
// folder. Windows' expand.exe extracts it with no compression code needed.
func buildStoreCab(files []cabWriteFile) ([]byte, error) {
	if len(files) == 0 {
		return nil, errors.New("cab: nothing to pack")
	}
	if len(files) > 0xffff {
		return nil, errors.New("cab: too many files")
	}
	const maxBlock = 32768
	total := 0
	fileTable := 0
	for _, f := range files {
		if f.Name == "" || strings.ContainsAny(f.Name, `/\`) || strings.IndexByte(f.Name, 0) >= 0 {
			return nil, fmt.Errorf("cab: invalid file name %q", f.Name)
		}
		total += len(f.Data)
		fileTable += 16 + len(f.Name) + 1
	}
	coffFiles := cabHeaderSize + 8
	coffCabStart := coffFiles + fileTable
	if coffCabStart%4 != 0 {
		coffCabStart += 4 - coffCabStart%4
	}
	numBlocks := (total + maxBlock - 1) / maxBlock
	cbCabinet := coffCabStart + total + numBlocks*8
	out := make([]byte, 0, cbCabinet)
	hdr := make([]byte, cabHeaderSize)
	copy(hdr[0:4], "MSCF")
	binary.LittleEndian.PutUint32(hdr[8:], uint32(cbCabinet))
	binary.LittleEndian.PutUint32(hdr[16:], uint32(coffFiles))
	hdr[24] = 3 // version minor
	hdr[25] = 1 // version major
	binary.LittleEndian.PutUint16(hdr[26:], 1)
	binary.LittleEndian.PutUint16(hdr[28:], uint16(len(files)))
	out = append(out, hdr...)
	fh := make([]byte, 8)
	binary.LittleEndian.PutUint32(fh[0:], uint32(coffCabStart))
	binary.LittleEndian.PutUint16(fh[4:], uint16(numBlocks))
	binary.LittleEndian.PutUint16(fh[6:], 0) // stored
	out = append(out, fh...)
	var off uint32
	for _, f := range files {
		fe := make([]byte, 16)
		binary.LittleEndian.PutUint32(fe[0:], uint32(len(f.Data)))
		binary.LittleEndian.PutUint32(fe[4:], off)
		binary.LittleEndian.PutUint16(fe[8:], 0)
		binary.LittleEndian.PutUint16(fe[10:], 0x0021) // 1980-01-01
		binary.LittleEndian.PutUint16(fe[12:], 0)
		binary.LittleEndian.PutUint16(fe[14:], 0x20) // archive attribute
		out = append(out, fe...)
		out = append(out, f.Name...)
		out = append(out, 0)
		off += uint32(len(f.Data))
	}
	for len(out) < coffCabStart {
		out = append(out, 0)
	}
	stream := make([]byte, 0, total)
	for _, f := range files {
		stream = append(stream, f.Data...)
	}
	for pos := 0; pos < len(stream); pos += maxBlock {
		end := pos + maxBlock
		if end > len(stream) {
			end = len(stream)
		}
		chunk := stream[pos:end]
		sizeBytes := []byte{byte(len(chunk)), byte(len(chunk) >> 8), byte(len(chunk)), byte(len(chunk) >> 8)}
		sum := cabChecksum(sizeBytes, cabChecksum(chunk, 0))
		bh := make([]byte, 8)
		binary.LittleEndian.PutUint32(bh[0:], sum)
		binary.LittleEndian.PutUint16(bh[4:], uint16(len(chunk)))
		binary.LittleEndian.PutUint16(bh[6:], uint16(len(chunk)))
		out = append(out, bh...)
		out = append(out, chunk...)
	}
	return out, nil
}
