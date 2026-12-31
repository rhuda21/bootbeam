package main

import (
	"encoding/binary"
	"errors"
	"io"
	"log"
	"math/bits"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	cowBlockSize   = 64 << 10
	cowHeaderSize  = 4096
	cowHeaderMagic = "EPXECOW1"
)

func diskOverlayDir(dataDir, diskID string) (string, bool) {
	if !strings.HasPrefix(diskID, "disk-") || len(diskID) != 17 {
		return "", false
	}
	for _, r := range diskID[5:] {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return "", false
		}
	}
	root := filepath.Join(dataDir, "overlays")
	dir := filepath.Join(root, diskID)
	rel, err := filepath.Rel(root, dir)
	return dir, err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func (a *App) diskHasOverlays(diskID string) bool {
	a.cowMu.Lock()
	for key := range a.cowOverlays {
		if strings.HasPrefix(key, diskID+"/") {
			a.cowMu.Unlock()
			return true
		}
	}
	a.cowMu.Unlock()
	dir, ok := diskOverlayDir(a.dir, diskID)
	if !ok {
		return true
	}
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) > 0 || err != nil && !os.IsNotExist(err)
}

func readCOWLayout(f *os.File, size int64) (int64, uint64, []byte, int64, error) {
	if size <= 0 || size%iscsiDiskBlockSize != 0 {
		return 0, 0, nil, 0, errors.New("invalid copy-on-write disk capacity")
	}
	info, err := f.Stat()
	if err != nil {
		return 0, 0, nil, 0, err
	}
	if info.Size() < cowHeaderSize {
		return 0, 0, nil, 0, errors.New("copy-on-write overlay header is truncated")
	}
	header := make([]byte, cowHeaderSize)
	if _, err := f.ReadAt(header, 0); err != nil {
		return 0, 0, nil, 0, err
	}
	blocks := uint64((size + cowBlockSize - 1) / cowBlockSize)
	bitmapLen := (blocks + 7) / 8
	dataOffset := int64((uint64(cowHeaderSize) + bitmapLen + 4095) &^ uint64(4095))
	if string(header[:8]) != cowHeaderMagic || binary.BigEndian.Uint32(header[8:12]) != 1 ||
		binary.BigEndian.Uint32(header[12:16]) != cowBlockSize || binary.BigEndian.Uint64(header[16:24]) != uint64(size) ||
		binary.BigEndian.Uint64(header[24:32]) != blocks || binary.BigEndian.Uint64(header[32:40]) != bitmapLen ||
		binary.BigEndian.Uint64(header[40:48]) != uint64(dataOffset) || info.Size() < dataOffset+int64(blocks)*cowBlockSize {
		return 0, 0, nil, 0, errors.New("copy-on-write overlay does not match its base disk")
	}
	bitmap := make([]byte, bitmapLen)
	if _, err := f.ReadAt(bitmap, cowHeaderSize); err != nil {
		return 0, 0, nil, 0, err
	}
	return dataOffset, blocks, bitmap, info.Size(), nil
}

func countMappedBlocks(bitmap []byte) uint64 {
	var n uint64
	for _, b := range bitmap {
		n += uint64(bits.OnesCount8(b))
	}
	return n
}

func (a *App) diskOverlayInUse(diskID string) bool {
	a.cowMu.Lock()
	defer a.cowMu.Unlock()
	if a.cowBusy[diskID] {
		return true
	}
	return a.diskOverlayRefsLocked(diskID)
}

// retainDiskBase counts a read-only session on a disk's shared base target.
// Saving an overlay refuses while such a session is open, and detaching or
// deleting the disk waits for it to close.
func (a *App) retainDiskBase(diskID string) (func(), error) {
	a.cowMu.Lock()
	defer a.cowMu.Unlock()
	if a.cowBusy[diskID] {
		return nil, errors.New("disk is being updated; retry shortly")
	}
	if a.cowBaseRefs == nil {
		a.cowBaseRefs = map[string]int{}
	}
	a.cowBaseRefs[diskID]++
	return func() {
		a.cowMu.Lock()
		defer a.cowMu.Unlock()
		if n := a.cowBaseRefs[diskID]; n <= 1 {
			delete(a.cowBaseRefs, diskID)
		} else {
			a.cowBaseRefs[diskID] = n - 1
		}
	}, nil
}

// diskOverlayRefsLocked reports whether an iSCSI session currently has this
// disk's base or one of its client overlays open. cowMu must be held.
func (a *App) diskOverlayRefsLocked(diskID string) bool {
	if a.cowBaseRefs[diskID] > 0 {
		return true
	}
	for key, ref := range a.cowOverlays {
		if strings.HasPrefix(key, diskID+"/") && ref.refs > 0 {
			return true
		}
	}
	return false
}

// compactExistingOverlays converts overlays left by older versions from
// full-size non-sparse files. It runs at startup before any iSCSI listener
// opens an overlay.
func (a *App) compactExistingOverlays() {
	type diskTarget struct {
		id, path string
		size     int64
	}
	a.mu.Lock()
	targets := make([]diskTarget, 0, len(a.st.Disks))
	for _, d := range a.st.Disks {
		if d != nil && d.Path != "" && d.Size > 0 {
			targets = append(targets, diskTarget{id: d.ID, path: d.Path, size: d.Size})
		}
	}
	a.mu.Unlock()
	for _, d := range targets {
		dir, ok := diskOverlayDir(a.dir, d.id)
		if !ok {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			if _, ok := overlayFileMAC(entry.Name()); !ok {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			c, err := openCOWDisk(d.path, path, d.size)
			if err != nil {
				log.Printf("iSCSI overlay %s: %v", path, err)
				continue
			}
			if err := c.Close(); err != nil {
				log.Printf("close iSCSI overlay %s: %v", path, err)
			}
		}
	}
}

type cowOverlayRef struct {
	disk *cowDisk
	refs int
}

// cowDisk presents an immutable base disk image (fixed or dynamic VHD, or
// VHDX) plus a sparse, persistent per-client overlay as one writable SCSI
// disk. The overlay works in virtual byte offsets, independent of the base
// image's on-disk layout.
type cowDisk struct {
	mu         sync.RWMutex
	base       diskImage
	delta      *os.File
	size       int64
	blocks     uint64
	dataOffset int64
	bitmap     []byte
}

func openCOWDisk(basePath, overlayPath string, size int64) (*cowDisk, error) {
	if size <= 0 || size%iscsiDiskBlockSize != 0 {
		return nil, errors.New("invalid copy-on-write disk capacity")
	}
	if err := os.MkdirAll(filepath.Dir(overlayPath), 0o700); err != nil {
		return nil, err
	}
	base, err := openDiskImage(basePath, false)
	if err != nil {
		return nil, err
	}
	if base.Size() != size {
		base.Close()
		return nil, errors.New("base disk image size does not match its registered capacity")
	}
	delta, err := os.OpenFile(overlayPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		base.Close()
		return nil, err
	}
	c := &cowDisk{base: base, delta: delta, size: size, blocks: uint64((size + cowBlockSize - 1) / cowBlockSize)}
	bitmapLen := (c.blocks + 7) / 8
	c.dataOffset = int64((uint64(cowHeaderSize) + bitmapLen + 4095) &^ uint64(4095))
	info, err := delta.Stat()
	if err != nil {
		c.Close()
		return nil, err
	}
	if info.Size() == 0 {
		// Mark the overlay sparse before extending it to the full disk size, so
		// unwritten blocks consume no space on NTFS.
		if err := makeFileSparse(delta); err != nil {
			log.Printf("iSCSI overlay %s: sparse file not supported: %v", overlayPath, err)
		}
		c.bitmap = make([]byte, bitmapLen)
		header := make([]byte, cowHeaderSize)
		copy(header[:8], cowHeaderMagic)
		binary.BigEndian.PutUint32(header[8:12], 1)
		binary.BigEndian.PutUint32(header[12:16], cowBlockSize)
		binary.BigEndian.PutUint64(header[16:24], uint64(size))
		binary.BigEndian.PutUint64(header[24:32], c.blocks)
		binary.BigEndian.PutUint64(header[32:40], bitmapLen)
		binary.BigEndian.PutUint64(header[40:48], uint64(c.dataOffset))
		if _, err = delta.WriteAt(header, 0); err == nil {
			_, err = delta.WriteAt(c.bitmap, cowHeaderSize)
		}
		if err == nil {
			err = delta.Truncate(c.dataOffset + int64(c.blocks)*cowBlockSize)
		}
		if err != nil {
			c.Close()
			return nil, err
		}
		return c, nil
	}
	dataOffset, blocks, bitmap, _, err := readCOWLayout(delta, size)
	if err != nil {
		c.Close()
		return nil, err
	}
	c.dataOffset, c.blocks, c.bitmap = dataOffset, blocks, bitmap
	// Older overlays were created as full-size non-sparse files. Convert them
	// once so their unused ranges are released.
	c.ensureSparseExisting()
	return c, nil
}

// ensureSparseExisting converts a previously non-sparse overlay and releases
// the blocks that are still served by the base image.
func (c *cowDisk) ensureSparseExisting() {
	if err := makeFileSparse(c.delta); err != nil {
		log.Printf("iSCSI overlay %s: could not enable sparse file: %v", c.delta.Name(), err)
		return
	}
	allocated, ok := fileAllocatedBytes(c.delta)
	if !ok {
		return
	}
	mapped := countMappedBlocks(c.bitmap)
	want := c.dataOffset + int64(mapped)*cowBlockSize
	if allocated <= want+(16<<20) {
		return
	}
	if err := c.punchUnmapped(); err != nil {
		log.Printf("iSCSI overlay %s: could not release unused space: %v", c.delta.Name(), err)
	}
}

func (c *cowDisk) punchUnmapped() error {
	runs := 0
	for block := uint64(0); block < c.blocks; {
		if c.isMapped(block) {
			block++
			continue
		}
		start := block
		for block < c.blocks && !c.isMapped(block) {
			block++
		}
		off := c.dataOffset + int64(start)*cowBlockSize
		length := int64(block-start) * cowBlockSize
		if err := zeroFileRange(c.delta, off, length); err != nil {
			return err
		}
		runs++
	}
	if runs > 0 {
		if err := c.delta.Sync(); err != nil {
			return err
		}
		log.Printf("iSCSI overlay %s: released unused space in %d range(s)", c.delta.Name(), runs)
	}
	return nil
}

func (c *cowDisk) changedBlocks() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return countMappedBlocks(c.bitmap)
}

func (c *cowDisk) ReadAt(dst []byte, off int64) (int, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if off < 0 || off >= c.size && len(dst) > 0 {
		return 0, errors.New("read outside virtual disk")
	}
	if len(dst) == 0 {
		return 0, nil
	}
	if int64(len(dst)) > c.size-off {
		dst = dst[:c.size-off]
	}
	read := 0
	for len(dst) > 0 {
		block := uint64(off / cowBlockSize)
		within := off % cowBlockSize
		n := cowBlockSize - int(within)
		if n > len(dst) {
			n = len(dst)
		}
		var nread int
		var err error
		if c.isMapped(block) {
			nread, err = c.delta.ReadAt(dst[:n], c.dataOffset+int64(block)*cowBlockSize+within)
		} else {
			nread, err = c.base.ReadAt(dst[:n], off)
		}
		if nread != n {
			if err == nil || err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return read, err
		}
		if err != nil {
			return read, err
		}
		read += n
		dst, off = dst[n:], off+int64(n)
	}
	if read == 0 {
		return 0, io.EOF
	}
	return read, nil
}

func (c *cowDisk) WriteAt(src []byte, off int64) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if off < 0 || off > c.size || int64(len(src)) > c.size-off {
		return 0, errors.New("write outside virtual disk")
	}
	written := 0
	var fresh []uint64 // blocks stored in the overlay for the first time
	for len(src) > 0 {
		block := uint64(off / cowBlockSize)
		within := off % cowBlockSize
		n := cowBlockSize - int(within)
		if n > len(src) {
			n = len(src)
		}
		if !c.isMapped(block) {
			buf := make([]byte, cowBlockSize)
			baseOffset := int64(block) * cowBlockSize
			baseLength := c.size - baseOffset
			if baseLength > cowBlockSize {
				baseLength = cowBlockSize
			}
			if _, err := c.base.ReadAt(buf[:baseLength], baseOffset); err != nil && err != io.EOF {
				return written, err
			}
			copy(buf[within:within+int64(n)], src[:n])
			if _, err := c.delta.WriteAt(buf, c.dataOffset+int64(block)*cowBlockSize); err != nil {
				return written, err
			}
			fresh = append(fresh, block)
		} else if _, err := c.delta.WriteAt(src[:n], c.dataOffset+int64(block)*cowBlockSize+within); err != nil {
			return written, err
		}
		written += n
		src, off = src[n:], off+int64(n)
	}
	if err := c.setMapped(fresh); err != nil {
		return 0, err
	}
	return written, nil
}

func (c *cowDisk) isMapped(block uint64) bool { return c.bitmap[block/8]&(1<<(block%8)) != 0 }

// setMapped marks consecutive blocks as stored in the overlay.
func (c *cowDisk) setMapped(blocks []uint64) error {
	if len(blocks) == 0 {
		return nil
	}
	// Persist the block payloads before publishing their allocation bits. A
	// crash before a bit is durable falls back to the base image rather than a
	// partially written overlay block. One flush covers the whole write: a
	// flush for every 64 KB made installing a system very slow.
	if err := c.delta.Sync(); err != nil {
		return err
	}
	first, last := blocks[0]/8, blocks[len(blocks)-1]/8
	for _, block := range blocks {
		c.bitmap[block/8] |= 1 << (block % 8)
	}
	_, err := c.delta.WriteAt(c.bitmap[first:last+1], int64(cowHeaderSize)+int64(first))
	return err
}

func (c *cowDisk) Sync() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.delta.Sync(); err != nil {
		return err
	}
	return nil
}

func (c *cowDisk) Close() error {
	var first error
	if c.delta != nil {
		if err := c.delta.Close(); err != nil {
			first = err
		}
	}
	if c.base != nil {
		if err := c.base.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (a *App) acquireCOW(key, basePath, overlayPath string, size int64) (*cowDisk, func(), error) {
	diskID := key
	if i := strings.IndexByte(key, '/'); i >= 0 {
		diskID = key[:i]
	}
	a.cowMu.Lock()
	defer a.cowMu.Unlock()
	if a.cowBusy[diskID] {
		return nil, nil, errors.New("disk is being updated; retry shortly")
	}
	if ref := a.cowOverlays[key]; ref != nil {
		ref.refs++
		return ref.disk, func() { a.releaseCOW(key, ref.disk) }, nil
	}
	disk, err := openCOWDisk(basePath, overlayPath, size)
	if err != nil {
		return nil, nil, err
	}
	if a.cowOverlays == nil {
		a.cowOverlays = map[string]*cowOverlayRef{}
	}
	ref := &cowOverlayRef{disk: disk, refs: 1}
	a.cowOverlays[key] = ref
	return disk, func() { a.releaseCOW(key, disk) }, nil
}

func (a *App) releaseCOW(key string, disk *cowDisk) {
	a.cowMu.Lock()
	defer a.cowMu.Unlock()
	if ref := a.cowOverlays[key]; ref != nil && ref.disk == disk {
		ref.refs--
		if ref.refs <= 0 {
			delete(a.cowOverlays, key)
			overlayPath := ""
			if disk != nil && disk.delta != nil {
				overlayPath = disk.delta.Name()
			}
			untouched := disk != nil && disk.changedBlocks() == 0
			if err := disk.Close(); err != nil {
				log.Printf("close iSCSI overlay %s: %v", key, err)
			}
			// A client that booted the SAN target but never wrote anything
			// leaves no useful state. Remove its empty overlay so the next
			// connection starts clean.
			if untouched && overlayPath != "" {
				if err := os.Remove(overlayPath); err != nil && !os.IsNotExist(err) {
					log.Printf("remove untouched iSCSI overlay %s: %v", key, err)
				}
			}
		}
	}
}
