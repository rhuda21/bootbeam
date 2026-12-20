package main

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

const (
	vhdFooterSize        = 512
	vhdDynamicHeaderSize = 1024
	vhdDynamicBlockSize  = 2 << 20
	vhdSectorSize        = 512
	vhdTypeFixed         = 2
	vhdTypeDynamic       = 3
	vhdTypeDifferencing  = 4
	vhdUnallocatedSector = 0xffffffff
)

// createFixedVHD creates a fixed-layout VHD. The disk's logical sectors begin
// at byte zero; the 512-byte VHD footer sits just beyond its advertised size.
func createFixedVHD(path string, size int64) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Truncate(size + vhdFooterSize); err != nil {
		return err
	}
	footer, err := vhdFooterBytes(size, vhdTypeFixed, ^uint64(0))
	if err != nil {
		return err
	}
	if _, err := f.WriteAt(footer, size); err != nil {
		return err
	}
	return f.Sync()
}

// inspectFixedVHD validates a fixed VHD and returns its virtual size.
func inspectFixedVHD(path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if info.IsDir() || info.Size() < vhdFooterSize {
		return 0, errors.New("not a fixed VHD file")
	}
	_, size, diskType, _, err := readVHDFooterAt(f, info.Size()-vhdFooterSize)
	if err != nil {
		return 0, err
	}
	if diskType != vhdTypeFixed {
		return 0, errors.New("only fixed VHD files are supported by this function")
	}
	if info.Size() != size+vhdFooterSize {
		return 0, errors.New("fixed VHD has an unsupported size or file length")
	}
	return size, nil
}

func resizeFixedVHD(path string, oldSize, newSize int64) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if oldSize <= 0 || newSize < oldSize || oldSize%512 != 0 || newSize%512 != 0 {
		return errors.New("invalid fixed VHD size")
	}
	// Clear the previous footer so the expanded sectors read as zeroes.
	if _, err := f.WriteAt(make([]byte, vhdFooterSize), oldSize); err != nil {
		return err
	}
	if err := f.Truncate(newSize + vhdFooterSize); err != nil {
		return err
	}
	footer, err := vhdFooterBytes(newSize, vhdTypeFixed, ^uint64(0))
	if err != nil {
		return err
	}
	if _, err := f.WriteAt(footer, newSize); err != nil {
		return err
	}
	return f.Sync()
}

func vhdFooterBytes(size int64, diskType uint32, dataOffset uint64) ([]byte, error) {
	if size <= 0 || size%vhdSectorSize != 0 {
		return nil, errors.New("invalid VHD size")
	}
	b := make([]byte, vhdFooterSize)
	copy(b[0:8], "conectix")
	binary.BigEndian.PutUint32(b[8:12], 2) // reserved feature bit required by VHD
	binary.BigEndian.PutUint32(b[12:16], 0x00010000)
	binary.BigEndian.PutUint64(b[16:24], dataOffset)
	const vhdEpoch = int64(946684800) // 2000-01-01 UTC
	stamp := time.Now().Unix() - vhdEpoch
	if stamp < 0 {
		stamp = 0
	}
	binary.BigEndian.PutUint32(b[24:28], uint32(stamp))
	copy(b[28:32], "win ") // Hyper-V creator app: readers trust current_size
	binary.BigEndian.PutUint32(b[32:36], 0x00010000)
	copy(b[36:40], "Wi2k")
	binary.BigEndian.PutUint64(b[40:48], uint64(size))
	binary.BigEndian.PutUint64(b[48:56], uint64(size))
	cyl, heads, sectors := vhdGeometry(uint64(size))
	binary.BigEndian.PutUint16(b[56:58], cyl)
	b[58], b[59] = heads, sectors
	binary.BigEndian.PutUint32(b[60:64], diskType)
	if _, err := rand.Read(b[68:84]); err != nil {
		return nil, err
	}
	var sum uint32
	for _, v := range b {
		sum += uint32(v)
	}
	binary.BigEndian.PutUint32(b[64:68], ^sum)
	return b, nil
}

// vhdChecksum is the one's complement byte sum used by both the VHD footer
// and the dynamic disk header, with the checksum field itself treated as zero.
func vhdChecksum(b []byte, checksumOffset int) uint32 {
	var sum uint32
	for i, v := range b {
		if i >= checksumOffset && i < checksumOffset+4 {
			continue
		}
		sum += uint32(v)
	}
	return ^sum
}

func readVHDFooterAt(f *os.File, off int64) ([]byte, int64, uint32, uint64, error) {
	var footer [vhdFooterSize]byte
	if _, err := f.ReadAt(footer[:], off); err != nil {
		if err == io.EOF {
			return nil, 0, 0, 0, errors.New("not a VHD or VHDX file")
		}
		return nil, 0, 0, 0, err
	}
	if string(footer[:8]) != "conectix" || binary.BigEndian.Uint32(footer[12:16]) != 0x00010000 {
		return nil, 0, 0, 0, errors.New("not a VHD or VHDX file")
	}
	checksum := binary.BigEndian.Uint32(footer[64:68])
	if vhdChecksum(footer[:], 64) != checksum {
		return nil, 0, 0, 0, errors.New("VHD footer checksum is invalid")
	}
	size := binary.BigEndian.Uint64(footer[48:56])
	if size == 0 || size%vhdSectorSize != 0 || size > uint64(maxVirtualDiskSize) {
		return nil, 0, 0, 0, errors.New("VHD has an unsupported size")
	}
	diskType := binary.BigEndian.Uint32(footer[60:64])
	dataOffset := binary.BigEndian.Uint64(footer[16:24])
	out := append([]byte(nil), footer[:]...)
	return out, int64(size), diskType, dataOffset, nil
}

func vhdGeometry(size uint64) (uint16, byte, byte) {
	sectors := uint64(17)
	tracks := size / 512 / sectors
	heads := uint64(4)
	if tracks >= 1024 {
		heads = 16
		sectors = 63
		tracks = size / 512 / sectors
	}
	if tracks > 65535*heads {
		tracks = 65535 * heads
	}
	cylinders := tracks / heads
	if cylinders == 0 {
		cylinders = 1
	}
	if cylinders > 65535 {
		cylinders = 65535
	}
	return uint16(cylinders), byte(heads), byte(sectors)
}

// openVHDImage parses a VHD footer from an already-open file and returns the
// matching virtual disk view.
func openVHDImage(f *os.File, info os.FileInfo, writable bool) (diskImage, error) {
	if info.Size() < vhdFooterSize {
		return nil, errors.New("not a VHD or VHDX file")
	}
	footer, size, diskType, dataOffset, err := readVHDFooterAt(f, info.Size()-vhdFooterSize)
	if err != nil {
		return nil, err
	}
	switch diskType {
	case vhdTypeFixed:
		if info.Size() != size+vhdFooterSize {
			return nil, errors.New("fixed VHD has an unsupported size or file length")
		}
		return &fixedVHDImage{f: f, size: size, writable: writable}, nil
	case vhdTypeDynamic:
		return openDynamicVHD(f, info, size, dataOffset, writable, footer)
	case vhdTypeDifferencing:
		return nil, errors.New("differencing VHD disks are not supported")
	default:
		return nil, fmt.Errorf("unsupported VHD disk type %d", diskType)
	}
}

// fixedVHDImage maps virtual offsets directly onto the VHD file before its
// trailing footer.
type fixedVHDImage struct {
	f        *os.File
	size     int64
	writable bool
}

func (v *fixedVHDImage) Size() int64    { return v.size }
func (v *fixedVHDImage) Format() string { return diskFormatVHDFixed }
func (v *fixedVHDImage) Close() error   { return v.f.Close() }
func (v *fixedVHDImage) Sync() error    { return v.f.Sync() }
func (v *fixedVHDImage) ReadAt(p []byte, off int64) (int, error) {
	return readDiskRange(v.f, v.size, p, off)
}
func (v *fixedVHDImage) WriteAt(p []byte, off int64) (int, error) {
	if !v.writable {
		return 0, errDiskReadOnly
	}
	if off < 0 || int64(len(p)) > v.size-off {
		return 0, errDiskOutOfRange
	}
	return v.f.WriteAt(p, off)
}

// dynamicVHDImage reads and writes a dynamic VHD. A block's BAT entry points
// at its sector bitmap sector; the block's data starts immediately after the
// bitmap. Only blocks actually written are allocated in the file.
type dynamicVHDImage struct {
	f           *os.File
	size        int64
	blockSize   int64
	bitmapSize  int64
	maxEntries  uint32
	tableOffset int64
	dataStart   int64
	writable    bool
	footer      []byte
	bitmapOnes  []byte
	fileSize    int64
	freeOffset  int64
	mu          sync.Mutex
}

func countBlocksForSize(size, blockSize int64) uint64 {
	if size <= 0 || blockSize <= 0 {
		return 0
	}
	return (uint64(size) + uint64(blockSize) - 1) / uint64(blockSize)
}

func dynamicVHDHeaderBytes(blockSize uint32, maxEntries uint32, tableOffset uint64) []byte {
	h := make([]byte, vhdDynamicHeaderSize)
	copy(h[0:8], "cxsparse")
	binary.BigEndian.PutUint64(h[8:16], ^uint64(0)) // no next header
	binary.BigEndian.PutUint64(h[16:24], tableOffset)
	binary.BigEndian.PutUint32(h[24:28], 0x00010000)
	binary.BigEndian.PutUint32(h[28:32], maxEntries)
	binary.BigEndian.PutUint32(h[32:36], blockSize)
	binary.BigEndian.PutUint32(h[36:40], vhdChecksum(h, 36))
	return h
}

func createDynamicVHD(path string, size int64) error {
	if size <= 0 || size%vhdSectorSize != 0 || size > maxVirtualDiskSize {
		return errors.New("invalid dynamic VHD size")
	}
	blockSize := int64(vhdDynamicBlockSize)
	maxEntries64 := countBlocksForSize(size, blockSize)
	if maxEntries64 == 0 || maxEntries64 > 0xffffffff {
		return errors.New("dynamic VHD is too large")
	}
	maxEntries := uint32(maxEntries64)
	tableOffset := int64(vhdFooterSize + vhdDynamicHeaderSize)
	batEnd := roundUpInt64(tableOffset+int64(maxEntries)*4, vhdSectorSize)

	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_ = makeFileSparse(f)

	footer, err := vhdFooterBytes(size, vhdTypeDynamic, vhdFooterSize)
	if err != nil {
		return err
	}
	if _, err := f.WriteAt(footer, 0); err != nil {
		return err
	}
	header := dynamicVHDHeaderBytes(uint32(blockSize), maxEntries, uint64(tableOffset))
	if _, err := f.WriteAt(header, vhdFooterSize); err != nil {
		return err
	}
	bat := make([]byte, batEnd-tableOffset)
	for i := range bat {
		bat[i] = 0xff
	}
	if _, err := f.WriteAt(bat, tableOffset); err != nil {
		return err
	}
	if _, err := f.WriteAt(footer, batEnd); err != nil {
		return err
	}
	return f.Sync()
}

func openDynamicVHD(f *os.File, info os.FileInfo, size int64, dataOffset uint64, writable bool, footer []byte) (diskImage, error) {
	fileSize := info.Size()
	if dataOffset < vhdFooterSize || int64(dataOffset) > fileSize-vhdDynamicHeaderSize {
		return nil, errors.New("dynamic VHD header offset is invalid")
	}
	header := make([]byte, vhdDynamicHeaderSize)
	if _, err := f.ReadAt(header, int64(dataOffset)); err != nil {
		return nil, errors.New("dynamic VHD header is truncated")
	}
	if string(header[0:8]) != "cxsparse" || binary.BigEndian.Uint32(header[24:28]) != 0x00010000 {
		return nil, errors.New("dynamic VHD header is invalid")
	}
	if vhdChecksum(header, 36) != binary.BigEndian.Uint32(header[36:40]) {
		return nil, errors.New("dynamic VHD header checksum is invalid")
	}
	tableOffset := binary.BigEndian.Uint64(header[16:24])
	maxEntries := binary.BigEndian.Uint32(header[28:32])
	blockSize := binary.BigEndian.Uint32(header[32:36])
	if blockSize < 512<<10 || blockSize > 256<<20 || blockSize&(blockSize-1) != 0 {
		return nil, fmt.Errorf("dynamic VHD block size %d is not supported", blockSize)
	}
	if maxEntries == 0 || tableOffset%vhdSectorSize != 0 || tableOffset > uint64(fileSize) {
		return nil, errors.New("dynamic VHD block table is invalid")
	}
	tableBytes := int64(maxEntries) * 4
	if tableOffset > uint64(fileSize) || int64(tableOffset)+tableBytes > fileSize {
		return nil, errors.New("dynamic VHD block table is truncated")
	}
	needed := countBlocksForSize(size, int64(blockSize))
	if needed > uint64(maxEntries) || needed == 0 {
		return nil, errors.New("dynamic VHD block table is too small for the disk size")
	}
	bitmapSize := ((int64(blockSize)/(8*vhdSectorSize) + vhdSectorSize - 1) / vhdSectorSize) * vhdSectorSize
	if bitmapSize <= 0 {
		return nil, errors.New("dynamic VHD block size is invalid")
	}
	dataStart := roundUpInt64(int64(tableOffset)+tableBytes, vhdSectorSize)
	if dataStart < vhdFooterSize+vhdDynamicHeaderSize {
		return nil, errors.New("dynamic VHD block table overlaps its header")
	}
	d := &dynamicVHDImage{
		f:           f,
		size:        size,
		blockSize:   int64(blockSize),
		bitmapSize:  bitmapSize,
		maxEntries:  maxEntries,
		tableOffset: int64(tableOffset),
		dataStart:   dataStart,
		writable:    writable,
		footer:      footer,
		bitmapOnes:  make([]byte, bitmapSize),
		fileSize:    fileSize,
	}
	for i := range d.bitmapOnes {
		d.bitmapOnes[i] = 0xff
	}
	if writable {
		if err := d.prepareWritable(); err != nil {
			return nil, err
		}
	}
	return d, nil
}

// prepareWritable validates the block allocation table and finds where the
// next allocated block (and its bitmap) begins. It runs only for writable
// opens, which happen during an overlay commit.
func (d *dynamicVHDImage) prepareWritable() error {
	free := d.dataStart
	const chunkEntries = 1 << 18 // 1 MiB of BAT entries per read
	buf := make([]byte, chunkEntries*4)
	total := uint64(d.maxEntries)
	for idx := uint64(0); idx < total; {
		count := uint64(chunkEntries)
		if total-idx < count {
			count = total - idx
		}
		if _, err := d.f.ReadAt(buf[:count*4], d.tableOffset+int64(idx)*4); err != nil {
			return fmt.Errorf("read dynamic VHD block table: %w", err)
		}
		for i := uint64(0); i < count; i++ {
			entry := binary.BigEndian.Uint32(buf[i*4 : i*4+4])
			if entry == vhdUnallocatedSector {
				continue
			}
			bitmapOff := int64(entry) * vhdSectorSize
			end := bitmapOff + d.bitmapSize + d.blockSize
			if bitmapOff < d.dataStart || end < bitmapOff || end > d.fileSize {
				return errors.New("dynamic VHD block points outside the file")
			}
			if end > free {
				free = end
			}
		}
		idx += count
	}
	if free+vhdFooterSize > d.fileSize {
		// A file longer than the allocated blocks plus footer is accepted:
		// the tail is unused (or an interrupted allocation) and the next
		// allocated block overwrites it.
		return errors.New("dynamic VHD is shorter than its allocated blocks and footer")
	}
	d.freeOffset = free
	return nil
}

func (d *dynamicVHDImage) Size() int64    { return d.size }
func (d *dynamicVHDImage) Format() string { return diskFormatVHDDynamic }
func (d *dynamicVHDImage) Close() error   { return d.f.Close() }
func (d *dynamicVHDImage) Sync() error    { return d.f.Sync() }

func (d *dynamicVHDImage) readBATEntry(index uint64) (uint32, error) {
	if index >= uint64(d.maxEntries) {
		return 0, errors.New("dynamic VHD block index is outside the block table")
	}
	var b [4]byte
	if _, err := d.f.ReadAt(b[:], d.tableOffset+int64(index)*4); err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint32(b[:]), nil
}

func (d *dynamicVHDImage) writeBATEntry(index uint64, entry uint32) error {
	if index >= uint64(d.maxEntries) {
		return errors.New("dynamic VHD block index is outside the block table")
	}
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], entry)
	_, err := d.f.WriteAt(b[:], d.tableOffset+int64(index)*4)
	return err
}

func (d *dynamicVHDImage) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errDiskOutOfRange
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off >= d.size {
		return 0, io.EOF
	}
	want := len(p)
	truncated := false
	if int64(len(p)) > d.size-off {
		p = p[:d.size-off]
		truncated = true
	}
	total := 0
	for len(p) > 0 {
		blockIndex := uint64(off / d.blockSize)
		within := off - int64(blockIndex)*d.blockSize
		n := int(d.blockSize - within)
		if n > len(p) {
			n = len(p)
		}
		entry, err := d.readBATEntry(blockIndex)
		if err != nil {
			return total, err
		}
		if entry == vhdUnallocatedSector {
			for i := 0; i < n; i++ {
				p[i] = 0
			}
		} else {
			bitmapOff := int64(entry) * vhdSectorSize
			dataOff := bitmapOff + d.bitmapSize
			if bitmapOff < d.dataStart || dataOff < bitmapOff || dataOff+d.blockSize > d.fileSize {
				return total, errors.New("dynamic VHD block points outside the file")
			}
			nread, err := d.f.ReadAt(p[:n], dataOff+within)
			if nread != n {
				if err == nil {
					err = io.ErrUnexpectedEOF
				}
				return total, err
			}
			if err != nil {
				return total, err
			}
			if err := d.maskAbsentSectors(bitmapOff, within, p[:n]); err != nil {
				return total, err
			}
		}
		total += n
		p = p[n:]
		off += int64(n)
	}
	if truncated || total < want {
		return total, io.EOF
	}
	return total, nil
}

func (d *dynamicVHDImage) allocateBlockLocked(index uint64) (uint32, error) {
	bitmapOff := d.freeOffset
	if bitmapOff%vhdSectorSize != 0 || bitmapOff/vhdSectorSize > int64(vhdUnallocatedSector)-1 {
		return 0, errors.New("dynamic VHD cannot address another block")
	}
	entry := uint32(bitmapOff / vhdSectorSize)
	if _, err := d.f.WriteAt(d.bitmapOnes, bitmapOff); err != nil {
		return 0, err
	}
	dataEnd := bitmapOff + d.bitmapSize + d.blockSize
	// The new footer is placed after the new data block. Writing it extends
	// the file, leaving the unwritten part of the block as zero holes.
	if _, err := d.f.WriteAt(d.footer, dataEnd); err != nil {
		return 0, err
	}
	if err := d.f.Truncate(dataEnd + vhdFooterSize); err != nil {
		return 0, err
	}
	d.freeOffset = dataEnd
	d.fileSize = dataEnd + vhdFooterSize
	return entry, nil
}

// maskAbsentSectors zeroes sectors whose bit in the block's sector bitmap is
// clear. VHD bitmaps are MSB-first: bit 7 of byte 0 is the block's first
// sector. Writers that only set the bits for written sectors therefore read
// the same zeros as a sparse block.
func (d *dynamicVHDImage) maskAbsentSectors(bitmapOff, within int64, p []byte) error {
	var small [512]byte
	bitmap := small[:]
	if d.bitmapSize > int64(len(bitmap)) {
		bitmap = make([]byte, d.bitmapSize)
	} else {
		bitmap = bitmap[:d.bitmapSize]
	}
	if _, err := d.f.ReadAt(bitmap, bitmapOff); err != nil {
		return err
	}
	for i := 0; i < len(p); {
		sec := (within + int64(i)) / vhdSectorSize
		byteIdx := sec / 8
		if byteIdx >= int64(len(bitmap)) {
			for ; i < len(p); i++ {
				p[i] = 0
			}
			break
		}
		b := bitmap[byteIdx]
		if b != 0xff && b&(0x80>>(uint(sec)%8)) == 0 {
			start := int64(sec)*vhdSectorSize - within
			end := start + vhdSectorSize
			if start < int64(i) {
				start = int64(i)
			}
			if end > int64(len(p)) {
				end = int64(len(p))
			}
			for j := int(start); j < int(end); j++ {
				p[j] = 0
			}
		}
		next := (sec+1)*vhdSectorSize - within
		if next <= int64(i) {
			next = int64(i) + 1
		}
		if next > int64(len(p)) {
			next = int64(len(p))
		}
		i = int(next)
	}
	return nil
}

func (d *dynamicVHDImage) ensureBlockBitmapLocked(bitmapOff int64) error {
	buf := make([]byte, d.bitmapSize)
	if _, err := d.f.ReadAt(buf, bitmapOff); err != nil {
		return err
	}
	allOnes := true
	for i, b := range buf {
		if b == 0xff {
			continue
		}
		allOnes = false
		// Sectors whose bit is clear are absent and read as zeros. Clear any
		// stale bytes in those sectors before marking the block fully valid,
		// so previously invisible data cannot become visible.
		var zeros [vhdSectorSize]byte
		sectors := uint64(d.blockSize / vhdSectorSize)
		for bit := uint(0); bit < 8; bit++ {
			sec := uint64(i)*8 + uint64(bit)
			if sec >= sectors || b&(0x80>>bit) != 0 {
				continue
			}
			sectorOff := bitmapOff + d.bitmapSize + int64(sec)*vhdSectorSize
			if _, err := d.f.WriteAt(zeros[:], sectorOff); err != nil {
				return err
			}
		}
	}
	if allOnes {
		return nil
	}
	_, err := d.f.WriteAt(d.bitmapOnes, bitmapOff)
	return err
}

func (d *dynamicVHDImage) WriteAt(p []byte, off int64) (int, error) {
	if !d.writable {
		return 0, errDiskReadOnly
	}
	if off < 0 || int64(len(p)) > d.size-off {
		return 0, errDiskOutOfRange
	}
	if len(p) == 0 {
		return 0, nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	total := 0
	for len(p) > 0 {
		blockIndex := uint64(off / d.blockSize)
		within := off - int64(blockIndex)*d.blockSize
		n := int(d.blockSize - within)
		if n > len(p) {
			n = len(p)
		}
		entry, err := d.readBATEntry(blockIndex)
		if err != nil {
			return total, err
		}
		allocated := false
		if entry == vhdUnallocatedSector {
			entry, err = d.allocateBlockLocked(blockIndex)
			if err != nil {
				return total, err
			}
			allocated = true
		}
		bitmapOff := int64(entry) * vhdSectorSize
		dataEnd := bitmapOff + d.bitmapSize + d.blockSize
		if bitmapOff < d.dataStart || dataEnd < bitmapOff || dataEnd > d.fileSize {
			return total, errors.New("dynamic VHD block points outside the file")
		}
		if !allocated {
			if err := d.ensureBlockBitmapLocked(bitmapOff); err != nil {
				return total, err
			}
		}
		dataOff := bitmapOff + d.bitmapSize + within
		if _, err := d.f.WriteAt(p[:n], dataOff); err != nil {
			return total, err
		}
		if allocated {
			if err := d.writeBATEntry(blockIndex, entry); err != nil {
				return total, err
			}
		}
		total += n
		p = p[n:]
		off += int64(n)
	}
	return total, nil
}
