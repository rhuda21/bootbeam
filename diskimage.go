package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

const (
	diskFormatVHDFixed    = "vhd-fixed"
	diskFormatVHDDynamic  = "vhd-dynamic"
	diskFormatVHDXDynamic = "vhdx-dynamic"
	diskFormatVHDXFixed   = "vhdx-fixed"
)

var (
	errDiskReadOnly   = errors.New("disk image is read-only")
	errDiskOutOfRange = errors.New("disk access outside virtual disk")
)

// diskImage is the virtual disk I/O used by iSCSI base targets and copy-on-write
// overlays. Offsets are byte offsets into the virtual disk, never raw file
// offsets, so fixed VHD, dynamic VHD and VHDX images behave the same way.
type diskImage interface {
	io.ReaderAt
	io.WriterAt
	Size() int64
	Format() string
	Sync() error
	Close() error
}

// diskFormatLabel returns a short human-readable name for a disk format.
func diskFormatLabel(format string) string {
	switch format {
	case diskFormatVHDFixed:
		return "fixed VHD"
	case diskFormatVHDDynamic:
		return "dynamic VHD"
	case diskFormatVHDXDynamic:
		return "dynamic VHDX"
	case diskFormatVHDXFixed:
		return "fixed VHDX"
	default:
		return "VHD"
	}
}

// normalizeDiskFormatChoice maps a form/API format value to a created disk
// format. Empty means the original fixed VHD layout.
func normalizeDiskFormatChoice(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "fixed", "vhd", "vhd-fixed", "fixed-vhd":
		return diskFormatVHDFixed, nil
	case "dynamic", "vhd-dynamic", "dynamic-vhd", "expandable", "vhd-expandable":
		return diskFormatVHDDynamic, nil
	case "vhdx", "vhdx-dynamic", "dynamic-vhdx", "expandable-vhdx":
		return diskFormatVHDXDynamic, nil
	default:
		return "", fmt.Errorf("unsupported disk format %q", value)
	}
}

func diskFormatIsVHDX(format string) bool {
	return strings.HasPrefix(format, "vhdx")
}

func diskFormatExt(format string) string {
	if diskFormatIsVHDX(format) {
		return ".vhdx"
	}
	return ".vhd"
}

// managedDiskPath builds the stored path for a managed disk.
func managedDiskPath(dataDir, diskID, format string) string {
	return dataDir + string(os.PathSeparator) + "disks" + string(os.PathSeparator) + diskID + diskFormatExt(format)
}

func roundUpInt64(value, align int64) int64 {
	if align <= 1 {
		return value
	}
	rem := value % align
	if rem == 0 {
		return value
	}
	return value + align - rem
}

// readDiskRange implements io.ReaderAt semantics for a virtual disk bounded
// by size. Reads crossing the end return the available prefix and io.EOF.
func readDiskRange(f *os.File, size int64, p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errDiskOutOfRange
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off >= size {
		return 0, io.EOF
	}
	want := len(p)
	truncated := false
	if int64(len(p)) > size-off {
		p = p[:size-off]
		truncated = true
	}
	n, err := f.ReadAt(p, off)
	if n == len(p) {
		if err == io.EOF && !truncated {
			err = nil
		}
		if truncated {
			return n, io.EOF
		}
		if err != nil {
			return n, err
		}
		if n < want {
			return n, io.EOF
		}
		return n, nil
	}
	if err == nil {
		err = io.EOF
	}
	return n, err
}

// openDiskImage opens a VHD (fixed or dynamic) or VHDX (fixed or dynamic)
// image and returns a virtual-offset view of it. writable should only be used
// for managed base images being updated by an overlay commit.
func openDiskImage(path string, writable bool) (diskImage, error) {
	flags := os.O_RDONLY
	if writable {
		flags = os.O_RDWR
	}
	f, err := os.OpenFile(path, flags, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if info.IsDir() {
		f.Close()
		return nil, errors.New("not a disk image file")
	}
	var magic [8]byte
	n, err := f.ReadAt(magic[:], 0)
	if err != nil && err != io.EOF {
		f.Close()
		return nil, err
	}
	var img diskImage
	if n == len(magic) && string(magic[:]) == vhdxFileSignature {
		img, err = openVHDXImage(f, info, writable)
	} else {
		img, err = openVHDImage(f, info, writable)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return img, nil
}

// inspectDiskImage returns the virtual size and format of an existing VHD or
// VHDX without modifying it.
func inspectDiskImage(path string) (int64, string, error) {
	img, err := openDiskImage(path, false)
	if err != nil {
		return 0, "", err
	}
	size, format := img.Size(), img.Format()
	if err := img.Close(); err != nil {
		return 0, "", err
	}
	return size, format, nil
}

// createDiskImage creates a new blank managed disk in the requested format.
func createDiskImage(path string, size int64, format string) error {
	switch format {
	case diskFormatVHDFixed:
		return createFixedVHD(path, size)
	case diskFormatVHDDynamic:
		return createDynamicVHD(path, size)
	case diskFormatVHDXDynamic:
		return createDynamicVHDX(path, size)
	default:
		return fmt.Errorf("unsupported disk format %q", format)
	}
}

// resizeDiskImage grows a managed disk in place when its container format
// allows it. Only fixed VHD is resized; dynamic formats would need a larger
// block allocation table and are rejected with a clear explanation.
func resizeDiskImage(path string, oldSize, newSize int64) error {
	size, format, err := inspectDiskImage(path)
	if err != nil {
		return err
	}
	if size != oldSize {
		return fmt.Errorf("disk image is %d bytes, expected %d", size, oldSize)
	}
	if format != diskFormatVHDFixed {
		return fmt.Errorf("resizing %s is not supported in place", diskFormatLabel(format))
	}
	return resizeFixedVHD(path, oldSize, newSize)
}
