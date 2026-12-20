package main

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

const (
	ioctlDiskGetLengthInfo    = 0x0007405C
	ioctlStorageQueryProperty = 0x002D1400
	maxProbeDisks             = 32
)

// diskInfo describes one physical disk in this computer.
type diskInfo struct {
	N     int    `json:"n"`
	Size  int64  `json:"size"`
	Model string `json:"model,omitempty"`
	Bus   string `json:"bus,omitempty"`
}

var procDeviceIoControl = syscall.NewLazyDLL("kernel32.dll").NewProc("DeviceIoControl")

// deviceIoControl calls kernel32 directly: the syscall package of the old Go
// release that builds this helper has no wrapper for it.
func deviceIoControl(f *os.File, code uint32, in *byte, inLen uint32, out *byte, outLen uint32, ret *uint32) error {
	r, _, e := procDeviceIoControl.Call(f.Fd(), uintptr(code), uintptr(unsafe.Pointer(in)), uintptr(inLen),
		uintptr(unsafe.Pointer(out)), uintptr(outLen), uintptr(unsafe.Pointer(ret)), 0)
	if r == 0 {
		return e
	}
	return nil
}

func physicalDrivePath(n int) string { return fmt.Sprintf(`\\.\PhysicalDrive%d`, n) }

func openDisk(n int) (*os.File, error) {
	return os.OpenFile(physicalDrivePath(n), os.O_RDONLY, 0)
}

func diskLength(f *os.File) (int64, error) {
	var n int64
	var ret uint32
	err := deviceIoControl(f, ioctlDiskGetLengthInfo, nil, 0, (*byte)(unsafe.Pointer(&n)), 8, &ret)
	if err != nil {
		return 0, err
	}
	return n, nil
}

func cString(b []byte, off uint32) string {
	if off == 0 || int(off) >= len(b) {
		return ""
	}
	end := int(off)
	for end < len(b) && b[end] != 0 {
		end++
	}
	s := string(b[off:end])
	for len(s) > 0 && s[len(s)-1] == ' ' {
		s = s[:len(s)-1]
	}
	return s
}

// diskModel asks the storage stack for the vendor, product name and bus type.
func diskModel(f *os.File) (string, string) {
	query := [12]byte{} // STORAGE_PROPERTY_QUERY: StorageDeviceProperty, PropertyStandardQuery
	out := make([]byte, 1024)
	var ret uint32
	err := deviceIoControl(f, ioctlStorageQueryProperty, &query[0], uint32(len(query)), &out[0], uint32(len(out)), &ret)
	if err != nil || ret < 32 {
		return "", ""
	}
	out = out[:ret]
	u32 := func(at int) uint32 { return *(*uint32)(unsafe.Pointer(&out[at])) }
	vendor := cString(out, u32(12))
	product := cString(out, u32(16))
	bus := map[uint32]string{1: "SCSI", 3: "SCSI", 7: "USB", 8: "RAID", 11: "SATA", 12: "SD", 14: "virtual", 16: "NVMe", 17: "SCM"}[u32(28)]
	name := product
	if vendor != "" {
		name = vendor + " " + product
	}
	return name, bus
}

// listDisks returns every physical disk Windows PE can see.
func listDisks() []diskInfo {
	var out []diskInfo
	for n := 0; n < maxProbeDisks; n++ {
		f, err := openDisk(n)
		if err != nil {
			continue
		}
		if size, err := diskLength(f); err == nil && size > 0 {
			model, bus := diskModel(f)
			out = append(out, diskInfo{N: n, Size: size, Model: model, Bus: bus})
		}
		f.Close()
	}
	return out
}
