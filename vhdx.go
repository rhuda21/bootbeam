package main

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"sync"
)

const (
	vhdxFileSignature       = "vhdxfile"
	vhdxHeader1Offset       = 64 << 10
	vhdxHeader2Offset       = 128 << 10
	vhdxRegionTable1Offset  = 192 << 10
	vhdxRegionTable2Offset  = 256 << 10
	vhdxHeaderSize          = 4 << 10
	vhdxRegionBlockSize     = 64 << 10
	vhdxMetadataTableSize   = 64 << 10
	vhdxMinRegionLength     = 1 << 20
	vhdxMinBlockSize        = 1 << 20
	vhdxMaxBlockSize        = 256 << 20
	vhdxDefaultBlockSize    = 2 << 20
	vhdxDefaultLogSize      = 1 << 20
	vhdxBATStateMask        = uint64(0x7)
	vhdxBATFileOffsetMask   = uint64(0xfffffffffff00000)
	vhdxPayloadNotPresent   = uint64(0)
	vhdxPayloadUndefined    = uint64(1)
	vhdxPayloadZero         = uint64(2)
	vhdxPayloadUnmapped     = uint64(3)
	vhdxPayloadUnmappedV095 = uint64(5)
	vhdxPayloadFullyPresent = uint64(6)
	vhdxPayloadPartial      = uint64(7)
)

var vhdxCRC32C = crc32.MakeTable(crc32.Castagnoli)

type vhdxGUID [16]byte

func makeVHDXGUID(data1 uint32, data2, data3 uint16, data4 [8]byte) (g vhdxGUID) {
	binary.LittleEndian.PutUint32(g[0:4], data1)
	binary.LittleEndian.PutUint16(g[4:6], data2)
	binary.LittleEndian.PutUint16(g[6:8], data3)
	copy(g[8:16], data4[:])
	return g
}

var (
	vhdxBATGuid            = makeVHDXGUID(0x2dc27766, 0xf623, 0x4200, [8]byte{0x9d, 0x64, 0x11, 0x5e, 0x9b, 0xfd, 0x4a, 0x08})
	vhdxMetadataGuid       = makeVHDXGUID(0x8b7ca206, 0x4790, 0x4b9a, [8]byte{0xb8, 0xfe, 0x57, 0x5f, 0x05, 0x0f, 0x88, 0x6e})
	vhdxFileParamsGuid     = makeVHDXGUID(0xcaa16737, 0xfa36, 0x4d43, [8]byte{0xb3, 0xb6, 0x33, 0xf0, 0xaa, 0x44, 0xe7, 0x6b})
	vhdxVirtualSizeGuid    = makeVHDXGUID(0x2fa54224, 0xcd1b, 0x4876, [8]byte{0xb2, 0x11, 0x5d, 0xbe, 0xd8, 0x3b, 0xf4, 0xb8})
	vhdxPage83Guid         = makeVHDXGUID(0xbeca12ab, 0xb2e6, 0x4523, [8]byte{0x93, 0xef, 0xc3, 0x09, 0xe0, 0x00, 0xc7, 0x46})
	vhdxLogicalSectorGuid  = makeVHDXGUID(0x8141bf1d, 0xa96f, 0x4709, [8]byte{0xba, 0x47, 0xf2, 0x33, 0xa8, 0xfa, 0xab, 0x5f})
	vhdxPhysicalSectorGuid = makeVHDXGUID(0xcda348c7, 0x445d, 0x4471, [8]byte{0x9c, 0xc9, 0xe9, 0x88, 0x52, 0x51, 0xc5, 0x56})
	vhdxParentLocatorGuid  = makeVHDXGUID(0xa8d35f2d, 0xb30b, 0x454d, [8]byte{0xab, 0xf7, 0xd3, 0xd8, 0x48, 0x34, 0xab, 0x0c})
)

func randomVHDXGUID() (g vhdxGUID) {
	for {
		if _, err := rand.Read(g[:]); err != nil {
			panic("crypto/rand failed: " + err.Error())
		}
		if g != (vhdxGUID{}) {
			return g
		}
	}
}

type vhdxHeaderFields struct {
	sequence      uint64
	fileWriteGUID vhdxGUID
	dataWriteGUID vhdxGUID
	logGUID       vhdxGUID
	logVersion    uint16
	version       uint16
	logLength     uint32
	logOffset     uint64
}

func parseVHDXHeader(f *os.File, off int64) (vhdxHeaderFields, [vhdxHeaderSize]byte, bool) {
	var h vhdxHeaderFields
	var raw [vhdxHeaderSize]byte
	if _, err := f.ReadAt(raw[:], off); err != nil {
		return h, raw, false
	}
	if string(raw[0:4]) != "head" {
		return h, raw, false
	}
	got := binary.LittleEndian.Uint32(raw[4:8])
	binary.LittleEndian.PutUint32(raw[4:8], 0)
	sum := crc32.Checksum(raw[:], vhdxCRC32C)
	binary.LittleEndian.PutUint32(raw[4:8], got)
	if sum != got {
		return h, raw, false
	}
	h.sequence = binary.LittleEndian.Uint64(raw[8:16])
	copy(h.fileWriteGUID[:], raw[16:32])
	copy(h.dataWriteGUID[:], raw[32:48])
	copy(h.logGUID[:], raw[48:64])
	h.logVersion = binary.LittleEndian.Uint16(raw[64:66])
	h.version = binary.LittleEndian.Uint16(raw[66:68])
	h.logLength = binary.LittleEndian.Uint32(raw[68:72])
	h.logOffset = binary.LittleEndian.Uint64(raw[72:80])
	if h.version != 1 {
		return h, raw, false
	}
	return h, raw, true
}

func writeVHDXHeader(f *os.File, off int64, h vhdxHeaderFields) error {
	var raw [vhdxHeaderSize]byte
	copy(raw[0:4], "head")
	binary.LittleEndian.PutUint64(raw[8:16], h.sequence)
	copy(raw[16:32], h.fileWriteGUID[:])
	copy(raw[32:48], h.dataWriteGUID[:])
	copy(raw[48:64], h.logGUID[:])
	binary.LittleEndian.PutUint16(raw[64:66], h.logVersion)
	binary.LittleEndian.PutUint16(raw[66:68], h.version)
	binary.LittleEndian.PutUint32(raw[68:72], h.logLength)
	binary.LittleEndian.PutUint64(raw[72:80], h.logOffset)
	binary.LittleEndian.PutUint32(raw[4:8], 0)
	binary.LittleEndian.PutUint32(raw[4:8], crc32.Checksum(raw[:], vhdxCRC32C))
	_, err := f.WriteAt(raw[:], off)
	return err
}

type vhdxRegionEntry struct {
	guid   vhdxGUID
	offset uint64
	length uint32
	flags  uint32
}

func parseVHDXRegionTable(f *os.File, off int64) ([]vhdxRegionEntry, bool) {
	var block [vhdxRegionBlockSize]byte
	if _, err := f.ReadAt(block[:], off); err != nil {
		return nil, false
	}
	if string(block[0:4]) != "regi" {
		return nil, false
	}
	got := binary.LittleEndian.Uint32(block[4:8])
	var check = block
	binary.LittleEndian.PutUint32(check[4:8], 0)
	if crc32.Checksum(check[:], vhdxCRC32C) != got {
		return nil, false
	}
	count := binary.LittleEndian.Uint32(block[8:12])
	if count > (vhdxRegionBlockSize-16)/32 {
		return nil, false
	}
	entries := make([]vhdxRegionEntry, 0, count)
	for i := uint32(0); i < count; i++ {
		base := 16 + int(i)*32
		var e vhdxRegionEntry
		copy(e.guid[:], block[base:base+16])
		e.offset = binary.LittleEndian.Uint64(block[base+16 : base+24])
		e.length = binary.LittleEndian.Uint32(block[base+24 : base+28])
		e.flags = binary.LittleEndian.Uint32(block[base+28 : base+32])
		entries = append(entries, e)
	}
	return entries, true
}

func buildVHDXRegionTable(entries []vhdxRegionEntry) []byte {
	block := make([]byte, vhdxRegionBlockSize)
	copy(block[0:4], "regi")
	binary.LittleEndian.PutUint32(block[8:12], uint32(len(entries)))
	for i, e := range entries {
		base := 16 + i*32
		copy(block[base:base+16], e.guid[:])
		binary.LittleEndian.PutUint64(block[base+16:base+24], e.offset)
		binary.LittleEndian.PutUint32(block[base+24:base+28], e.length)
		binary.LittleEndian.PutUint32(block[base+28:base+32], e.flags)
	}
	binary.LittleEndian.PutUint32(block[4:8], 0)
	binary.LittleEndian.PutUint32(block[4:8], crc32.Checksum(block, vhdxCRC32C))
	return block
}

type vhdxMetaEntry struct {
	guid   vhdxGUID
	offset uint32
	length uint32
	flags  uint32
}

func knownVHDXMetadataGUID(g vhdxGUID) bool {
	switch g {
	case vhdxFileParamsGuid, vhdxVirtualSizeGuid, vhdxPage83Guid, vhdxLogicalSectorGuid, vhdxPhysicalSectorGuid, vhdxParentLocatorGuid:
		return true
	}
	return false
}

func readVHDXMetadata(f *os.File, regionOff, regionLen, fileSize int64) (map[vhdxGUID]vhdxMetaEntry, error) {
	if regionLen < vhdxMetadataTableSize || regionOff < 0 || regionOff > fileSize || regionLen > fileSize-regionOff {
		return nil, errors.New("VHDX metadata region is invalid")
	}
	table := make([]byte, vhdxMetadataTableSize)
	if _, err := f.ReadAt(table, regionOff); err != nil {
		return nil, fmt.Errorf("read VHDX metadata table: %w", err)
	}
	if string(table[0:8]) != "metadata" {
		return nil, errors.New("VHDX metadata table signature is invalid")
	}
	count := int(binary.LittleEndian.Uint16(table[10:12]))
	if count > (vhdxMetadataTableSize-32)/32 {
		return nil, errors.New("VHDX metadata table is too large")
	}
	out := make(map[vhdxGUID]vhdxMetaEntry, count)
	for i := 0; i < count; i++ {
		base := 32 + i*32
		var e vhdxMetaEntry
		copy(e.guid[:], table[base:base+16])
		e.offset = binary.LittleEndian.Uint32(table[base+16 : base+20])
		e.length = binary.LittleEndian.Uint32(table[base+20 : base+24])
		e.flags = binary.LittleEndian.Uint32(table[base+24 : base+28])
		if _, exists := out[e.guid]; exists {
			return nil, errors.New("VHDX metadata table has duplicate entries")
		}
		if e.flags&0x04 != 0 && !knownVHDXMetadataGUID(e.guid) {
			return nil, errors.New("VHDX uses an unsupported required metadata item")
		}
		out[e.guid] = e
	}
	return out, nil
}

func readVHDXMetadataItem(f *os.File, regionOff, regionLen int64, e vhdxMetaEntry) ([]byte, error) {
	if e.offset < vhdxMetadataTableSize || int64(e.offset)+int64(e.length) > regionLen {
		return nil, errors.New("VHDX metadata item is outside the metadata region")
	}
	if e.length > 1<<20 {
		return nil, errors.New("VHDX metadata item is too large")
	}
	buf := make([]byte, e.length)
	if e.length == 0 {
		return buf, nil
	}
	if _, err := f.ReadAt(buf, regionOff+int64(e.offset)); err != nil {
		return nil, fmt.Errorf("read VHDX metadata item: %w", err)
	}
	return buf, nil
}

func vhdxLogHasActiveEntry(f *os.File, off, length int64, guid vhdxGUID) (bool, error) {
	const chunkSize = 64 << 10
	buf := make([]byte, chunkSize)
	for base := int64(0); base+4096 <= length; {
		n := int64(chunkSize)
		if length-base < n {
			n = length - base
		}
		if _, err := f.ReadAt(buf[:n], off+base); err != nil {
			return false, fmt.Errorf("read VHDX log: %w", err)
		}
		for pos := int64(0); pos+64 <= n; pos += 4096 {
			sec := buf[pos : pos+64]
			if string(sec[0:4]) != "loge" {
				continue
			}
			entryLen := binary.LittleEndian.Uint32(sec[8:12])
			if entryLen < 4096 || entryLen%4096 != 0 || int64(entryLen) > length {
				continue
			}
			var g vhdxGUID
			copy(g[:], sec[32:48])
			if g == guid {
				return true, nil
			}
		}
		base += n
	}
	return false, nil
}

type vhdxImage struct {
	f                 *os.File
	size              int64
	writable          bool
	format            string
	blockSize         int64
	logicalSectorSize uint32
	chunkRatio        uint64
	batEntries        uint64
	batOffset         int64
	batLength         int64
	metadataOffset    int64
	metadataLength    int64
	fileSize          int64
	header            vhdxHeaderFields
	headerIndex       int
	headersUpdated    bool
	mu                sync.Mutex
}

func openVHDXImage(f *os.File, info os.FileInfo, writable bool) (diskImage, error) {
	fileSize := info.Size()
	if fileSize < vhdxRegionTable2Offset+vhdxRegionBlockSize {
		return nil, errors.New("VHDX file is too short")
	}
	h1, raw1, ok1 := parseVHDXHeader(f, vhdxHeader1Offset)
	h2, raw2, ok2 := parseVHDXHeader(f, vhdxHeader2Offset)
	var active vhdxHeaderFields
	var headerIndex int
	switch {
	case ok1 && !ok2:
		active, headerIndex = h1, 0
	case !ok1 && ok2:
		active, headerIndex = h2, 1
	case ok1 && ok2:
		switch {
		case h1.sequence > h2.sequence:
			active, headerIndex = h1, 0
		case h2.sequence > h1.sequence:
			active, headerIndex = h2, 1
		case raw1 == raw2:
			active, headerIndex = h1, 0
		default:
			return nil, errors.New("VHDX headers have the same sequence number but different contents")
		}
	default:
		return nil, errors.New("VHDX has no valid header")
	}
	if active.logVersion != 0 {
		return nil, errors.New("unsupported VHDX log version")
	}
	if active.logGUID != (vhdxGUID{}) {
		if active.logLength == 0 || active.logLength%vhdxDefaultLogSize != 0 ||
			active.logOffset < vhdxDefaultLogSize || active.logOffset%vhdxDefaultLogSize != 0 ||
			active.logOffset > uint64(fileSize) || uint64(active.logLength) > uint64(fileSize)-active.logOffset {
			return nil, errors.New("VHDX log header is invalid")
		}
		has, err := vhdxLogHasActiveEntry(f, int64(active.logOffset), int64(active.logLength), active.logGUID)
		if err != nil {
			return nil, err
		}
		if has {
			return nil, errors.New("VHDX has an unflushed log; open and detach it cleanly in Windows/Hyper-V (or replay the VHDX log) before using it here")
		}
	}

	entries, ok := parseVHDXRegionTable(f, vhdxRegionTable1Offset)
	if !ok {
		entries, ok = parseVHDXRegionTable(f, vhdxRegionTable2Offset)
	}
	if !ok {
		return nil, errors.New("VHDX region table is invalid")
	}
	var bat, meta *vhdxRegionEntry
	for i := range entries {
		e := entries[i]
		switch e.guid {
		case vhdxBATGuid:
			if bat != nil {
				return nil, errors.New("VHDX region table has duplicate BAT regions")
			}
			cp := e
			bat = &cp
		case vhdxMetadataGuid:
			if meta != nil {
				return nil, errors.New("VHDX region table has duplicate metadata regions")
			}
			cp := e
			meta = &cp
		default:
			if e.flags&0x01 != 0 {
				return nil, errors.New("VHDX uses an unsupported required region")
			}
		}
	}
	if bat == nil || meta == nil {
		return nil, errors.New("VHDX region table is missing the BAT or metadata region")
	}
	regionFits := func(e *vhdxRegionEntry) bool {
		return e.length > 0 && e.length%vhdxMinRegionLength == 0 && e.offset%vhdxMinRegionLength == 0 &&
			e.offset >= vhdxMinRegionLength && e.offset <= uint64(fileSize) && uint64(e.length) <= uint64(fileSize)-e.offset
	}
	if !regionFits(bat) || !regionFits(meta) {
		return nil, errors.New("VHDX region lies outside the file or is not 1 MB aligned")
	}
	if bat.offset < meta.offset+uint64(meta.length) && meta.offset < bat.offset+uint64(bat.length) {
		return nil, errors.New("VHDX BAT and metadata regions overlap")
	}

	md, err := readVHDXMetadata(f, int64(meta.offset), int64(meta.length), fileSize)
	if err != nil {
		return nil, err
	}
	need := []vhdxGUID{vhdxFileParamsGuid, vhdxVirtualSizeGuid, vhdxPage83Guid, vhdxLogicalSectorGuid, vhdxPhysicalSectorGuid}
	for _, g := range need {
		if _, ok := md[g]; !ok {
			return nil, errors.New("VHDX is missing a required metadata item")
		}
	}
	if _, ok := md[vhdxParentLocatorGuid]; ok {
		return nil, errors.New("differencing VHDX disks with a parent locator are not supported")
	}
	params, err := readVHDXMetadataItem(f, int64(meta.offset), int64(meta.length), md[vhdxFileParamsGuid])
	if err != nil {
		return nil, err
	}
	if len(params) < 8 {
		return nil, errors.New("VHDX file parameters metadata is too short")
	}
	blockSize := int64(binary.LittleEndian.Uint32(params[0:4]))
	paramsFlags := binary.LittleEndian.Uint32(params[4:8])
	if paramsFlags&^uint32(0x03) != 0 {
		return nil, fmt.Errorf("VHDX uses unsupported file parameter flags %#x", paramsFlags)
	}
	if paramsFlags&0x02 != 0 {
		return nil, errors.New("differencing VHDX disks are not supported")
	}
	if blockSize < vhdxMinBlockSize || blockSize > vhdxMaxBlockSize || blockSize&(blockSize-1) != 0 {
		return nil, fmt.Errorf("VHDX block size %d is not supported", blockSize)
	}
	sizeItem, err := readVHDXMetadataItem(f, int64(meta.offset), int64(meta.length), md[vhdxVirtualSizeGuid])
	if err != nil {
		return nil, err
	}
	if len(sizeItem) < 8 {
		return nil, errors.New("VHDX virtual disk size metadata is too short")
	}
	size64 := binary.LittleEndian.Uint64(sizeItem[0:8])
	sectorItem, err := readVHDXMetadataItem(f, int64(meta.offset), int64(meta.length), md[vhdxLogicalSectorGuid])
	if err != nil {
		return nil, err
	}
	if len(sectorItem) < 4 {
		return nil, errors.New("VHDX logical sector size metadata is too short")
	}
	logicalSector := binary.LittleEndian.Uint32(sectorItem[0:4])
	if logicalSector != 512 && logicalSector != 4096 {
		return nil, fmt.Errorf("VHDX logical sector size %d is not supported", logicalSector)
	}
	physItem, err := readVHDXMetadataItem(f, int64(meta.offset), int64(meta.length), md[vhdxPhysicalSectorGuid])
	if err != nil {
		return nil, err
	}
	if len(physItem) < 4 {
		return nil, errors.New("VHDX physical sector size metadata is too short")
	}
	if _, err := readVHDXMetadataItem(f, int64(meta.offset), int64(meta.length), md[vhdxPage83Guid]); err != nil {
		return nil, err
	}
	if size64 == 0 || size64%uint64(logicalSector) != 0 || size64 > uint64(maxVirtualDiskSize) || size64 > uint64(^uint64(0)>>1) {
		return nil, errors.New("VHDX virtual disk size is not supported")
	}
	size := int64(size64)
	chunkRatio := ((uint64(1) << 23) * uint64(logicalSector)) / uint64(blockSize)
	if chunkRatio == 0 {
		return nil, errors.New("VHDX block and sector sizes produce an invalid chunk ratio")
	}
	dataBlocks := countBlocksForSize(size, blockSize)
	if dataBlocks == 0 {
		return nil, errors.New("VHDX virtual disk size is too small")
	}
	batEntries := dataBlocks + (dataBlocks-1)/chunkRatio
	if batEntries == 0 || batEntries > uint64(bat.length)/8 {
		return nil, errors.New("VHDX BAT region is too small for the virtual disk size")
	}
	format := diskFormatVHDXDynamic
	if paramsFlags&0x01 != 0 {
		format = diskFormatVHDXFixed
	}
	return &vhdxImage{
		f:                 f,
		size:              size,
		writable:          writable,
		format:            format,
		blockSize:         blockSize,
		logicalSectorSize: logicalSector,
		chunkRatio:        chunkRatio,
		batEntries:        batEntries,
		batOffset:         int64(bat.offset),
		batLength:         int64(bat.length),
		metadataOffset:    int64(meta.offset),
		metadataLength:    int64(meta.length),
		fileSize:          fileSize,
		header:            active,
		headerIndex:       headerIndex,
	}, nil
}

func (v *vhdxImage) Size() int64    { return v.size }
func (v *vhdxImage) Format() string { return v.format }
func (v *vhdxImage) Close() error   { return v.f.Close() }
func (v *vhdxImage) Sync() error    { return v.f.Sync() }

func (v *vhdxImage) readBATEntry(index uint64) (uint64, error) {
	if index >= v.batEntries {
		return 0, errors.New("VHDX BAT index is outside the block allocation table")
	}
	var b [8]byte
	if _, err := v.f.ReadAt(b[:], v.batOffset+int64(index)*8); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(b[:]), nil
}

func (v *vhdxImage) writeBATEntry(index uint64, entry uint64) error {
	if index >= v.batEntries {
		return errors.New("VHDX BAT index is outside the block allocation table")
	}
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], entry)
	_, err := v.f.WriteAt(b[:], v.batOffset+int64(index)*8)
	return err
}

func (v *vhdxImage) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errDiskOutOfRange
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off >= v.size {
		return 0, io.EOF
	}
	want := len(p)
	truncated := false
	if int64(len(p)) > v.size-off {
		p = p[:v.size-off]
		truncated = true
	}
	total := 0
	for len(p) > 0 {
		blockIndex := uint64(off / v.blockSize)
		within := off - int64(blockIndex)*v.blockSize
		n := int(v.blockSize - within)
		if n > len(p) {
			n = len(p)
		}
		batIndex := blockIndex + blockIndex/v.chunkRatio
		entry, err := v.readBATEntry(batIndex)
		if err != nil {
			return total, err
		}
		state := entry & vhdxBATStateMask
		switch state {
		case vhdxPayloadNotPresent, vhdxPayloadUndefined, vhdxPayloadZero, vhdxPayloadUnmapped, vhdxPayloadUnmappedV095:
			for i := 0; i < n; i++ {
				p[i] = 0
			}
		case vhdxPayloadFullyPresent:
			blockOff := int64(entry & vhdxBATFileOffsetMask)
			if blockOff < vhdxMinBlockSize || blockOff > v.fileSize || within+int64(n) > v.fileSize-blockOff {
				return total, errors.New("VHDX block points outside the file")
			}
			nread, err := v.f.ReadAt(p[:n], blockOff+within)
			if nread != n {
				if err == nil {
					err = io.ErrUnexpectedEOF
				}
				return total, err
			}
			if err != nil {
				return total, err
			}
		case vhdxPayloadPartial:
			return total, errors.New("VHDX differencing (partially present) blocks are not supported")
		default:
			return total, fmt.Errorf("VHDX block uses unsupported state %d", state)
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

// updateHeadersLocked writes both VHDX headers with increasing sequence
// numbers and fresh write GUIDs, following the spec's header update rules.
func (v *vhdxImage) updateHeadersLocked() error {
	cur := v.headerIndex
	for i := 0; i < 2; i++ {
		next := 1 - cur
		h := v.header
		h.sequence++
		h.fileWriteGUID = randomVHDXGUID()
		h.dataWriteGUID = randomVHDXGUID()
		h.logGUID = vhdxGUID{}
		h.logVersion = 0
		h.version = 1
		off := int64(vhdxHeader1Offset)
		if next == 1 {
			off = vhdxHeader2Offset
		}
		if err := writeVHDXHeader(v.f, off, h); err != nil {
			return err
		}
		v.header = h
		v.headerIndex = next
		cur = next
	}
	return nil
}

func (v *vhdxImage) WriteAt(p []byte, off int64) (int, error) {
	if !v.writable {
		return 0, errDiskReadOnly
	}
	if off < 0 || int64(len(p)) > v.size-off {
		return 0, errDiskOutOfRange
	}
	if len(p) == 0 {
		return 0, nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.headersUpdated {
		if err := v.updateHeadersLocked(); err != nil {
			return 0, err
		}
		v.headersUpdated = true
	}
	total := 0
	for len(p) > 0 {
		blockIndex := uint64(off / v.blockSize)
		within := off - int64(blockIndex)*v.blockSize
		n := int(v.blockSize - within)
		if n > len(p) {
			n = len(p)
		}
		batIndex := blockIndex + blockIndex/v.chunkRatio
		entry, err := v.readBATEntry(batIndex)
		if err != nil {
			return total, err
		}
		state := entry & vhdxBATStateMask
		blockOff := int64(0)
		allocated := false
		switch state {
		case vhdxPayloadNotPresent, vhdxPayloadUndefined, vhdxPayloadZero, vhdxPayloadUnmapped, vhdxPayloadUnmappedV095:
			if v.format == diskFormatVHDXFixed {
				return total, errors.New("fixed VHDX block is not present")
			}
			newOff := roundUpInt64(v.fileSize, vhdxMinBlockSize)
			if newOff < vhdxMinBlockSize || uint64(newOff) > vhdxBATFileOffsetMask || v.blockSize > int64(^uint64(0)>>1)-newOff {
				return total, errors.New("VHDX file is too large to allocate another block")
			}
			if err := v.f.Truncate(newOff + v.blockSize); err != nil {
				return total, err
			}
			v.fileSize = newOff + v.blockSize
			blockOff = newOff
			allocated = true
		case vhdxPayloadFullyPresent:
			blockOff = int64(entry & vhdxBATFileOffsetMask)
			if blockOff < vhdxMinBlockSize || blockOff > v.fileSize || within+int64(n) > v.fileSize-blockOff {
				return total, errors.New("VHDX block points outside the file")
			}
		default:
			return total, fmt.Errorf("cannot write to a VHDX block in state %d", state)
		}
		if _, err := v.f.WriteAt(p[:n], blockOff+within); err != nil {
			return total, err
		}
		if allocated {
			newEntry := (uint64(blockOff) & vhdxBATFileOffsetMask) | vhdxPayloadFullyPresent
			if err := v.writeBATEntry(batIndex, newEntry); err != nil {
				return total, err
			}
		}
		total += n
		p = p[n:]
		off += int64(n)
	}
	return total, nil
}

func buildVHDXMetadata(size int64, blockSize int64, logicalSector uint32) ([]byte, []byte) {
	table := make([]byte, vhdxMetadataTableSize)
	copy(table[0:8], "metadata")
	binary.LittleEndian.PutUint16(table[8:10], 0)
	binary.LittleEndian.PutUint16(table[10:12], 5)

	items := make([]byte, 0, 40)
	add := func(index int, guid vhdxGUID, data []byte, flags uint32) {
		base := 32 + index*32
		copy(table[base:base+16], guid[:])
		binary.LittleEndian.PutUint32(table[base+16:base+20], uint32(vhdxMetadataTableSize+len(items)))
		binary.LittleEndian.PutUint32(table[base+20:base+24], uint32(len(data)))
		binary.LittleEndian.PutUint32(table[base+24:base+28], flags)
		binary.LittleEndian.PutUint32(table[base+28:base+32], 0)
		items = append(items, data...)
	}

	params := make([]byte, 8)
	binary.LittleEndian.PutUint32(params[0:4], uint32(blockSize))
	binary.LittleEndian.PutUint32(params[4:8], 0) // dynamic: blocks may be unallocated
	add(0, vhdxFileParamsGuid, params, 0x04)

	virtualSize := make([]byte, 8)
	binary.LittleEndian.PutUint64(virtualSize, uint64(size))
	add(1, vhdxVirtualSizeGuid, virtualSize, 0x06)

	page83 := randomVHDXGUID()
	add(2, vhdxPage83Guid, page83[:], 0x06)

	sector := make([]byte, 4)
	binary.LittleEndian.PutUint32(sector, logicalSector)
	add(3, vhdxLogicalSectorGuid, sector, 0x06)
	add(4, vhdxPhysicalSectorGuid, sector, 0x06)
	return table, items
}

func vhdxUTF16LE(s string) []byte {
	out := make([]byte, 0, len(s)*2)
	for _, r := range s {
		if r <= 0xffff {
			out = append(out, byte(r), byte(r>>8))
		}
	}
	return out
}

func createDynamicVHDX(path string, size int64) error {
	if size <= 0 || size%vhdSectorSize != 0 || size > maxVirtualDiskSize {
		return errors.New("invalid VHDX size")
	}
	blockSize := int64(vhdxDefaultBlockSize)
	logicalSector := uint32(512)
	chunkRatio := ((uint64(1) << 23) * uint64(logicalSector)) / uint64(blockSize)
	dataBlocks := countBlocksForSize(size, blockSize)
	if dataBlocks == 0 {
		return errors.New("VHDX virtual disk size is too small")
	}
	batEntries := dataBlocks + (dataBlocks-1)/chunkRatio
	batLength := roundUpInt64(int64(batEntries)*8, vhdxMinRegionLength)
	metadataOffset := int64(2 << 20)
	metadataLength := int64(1 << 20)
	batOffset := metadataOffset + metadataLength
	dataStart := batOffset + batLength

	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_ = makeFileSparse(f)

	fileID := append([]byte(vhdxFileSignature), vhdxUTF16LE("Bootbeam")...)
	if _, err := f.WriteAt(fileID, 0); err != nil {
		return err
	}

	fileGUID := randomVHDXGUID()
	dataGUID := randomVHDXGUID()
	header := vhdxHeaderFields{
		fileWriteGUID: fileGUID,
		dataWriteGUID: dataGUID,
		logVersion:    0,
		version:       1,
		logLength:     vhdxDefaultLogSize,
		logOffset:     vhdxDefaultLogSize,
	}
	header.sequence = 1
	if err := writeVHDXHeader(f, vhdxHeader1Offset, header); err != nil {
		return err
	}
	header.sequence = 2
	if err := writeVHDXHeader(f, vhdxHeader2Offset, header); err != nil {
		return err
	}

	region := buildVHDXRegionTable([]vhdxRegionEntry{
		{guid: vhdxBATGuid, offset: uint64(batOffset), length: uint32(batLength), flags: 0x01},
		{guid: vhdxMetadataGuid, offset: uint64(metadataOffset), length: uint32(metadataLength), flags: 0x01},
	})
	if _, err := f.WriteAt(region, vhdxRegionTable1Offset); err != nil {
		return err
	}
	if _, err := f.WriteAt(region, vhdxRegionTable2Offset); err != nil {
		return err
	}

	table, items := buildVHDXMetadata(size, blockSize, logicalSector)
	if _, err := f.WriteAt(table, metadataOffset); err != nil {
		return err
	}
	if _, err := f.WriteAt(items, metadataOffset+vhdxMetadataTableSize); err != nil {
		return err
	}
	if err := f.Truncate(dataStart); err != nil {
		return err
	}
	return f.Sync()
}
