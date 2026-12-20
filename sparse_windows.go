//go:build windows

package main

import (
	"os"
	"syscall"
	"unsafe"
)

const (
	fsctlSetSparse   = 0x000900c4
	fsctlSetZeroData = 0x000980c8
)

var (
	kernel32Sparse                   = syscall.NewLazyDLL("kernel32.dll")
	procDeviceIoControl              = kernel32Sparse.NewProc("DeviceIoControl")
	procGetFileInformationByHandleEx = kernel32Sparse.NewProc("GetFileInformationByHandleEx")
)

type fileSetSparseBuffer struct{ SetSparse byte }

type fileZeroDataInfo struct {
	FileOffset      int64
	BeyondFinalZero int64
}

type fileStandardInfo struct {
	AllocationSize int64
	EndOfFile      int64
	NumberOfLinks  uint32
	DeletePending  byte
	Directory      byte
}

// makeFileSparse marks the file sparse before it is extended to the full disk
// size. NTFS then leaves unwritten overlay blocks unallocated instead of
// reserving the whole virtual disk.
func makeFileSparse(f *os.File) error {
	in := fileSetSparseBuffer{SetSparse: 1}
	var ret uint32
	r1, _, err := procDeviceIoControl.Call(
		f.Fd(), fsctlSetSparse,
		uintptr(unsafe.Pointer(&in)), unsafe.Sizeof(in),
		0, 0,
		uintptr(unsafe.Pointer(&ret)), 0,
	)
	if r1 == 0 {
		if e, ok := err.(syscall.Errno); ok && e != 0 {
			return e
		}
		if err != nil && err != syscall.Errno(0) {
			return err
		}
		return syscall.EINVAL
	}
	return nil
}

// zeroFileRange releases an unused range in a sparse overlay.
func zeroFileRange(f *os.File, off, length int64) error {
	if length <= 0 {
		return nil
	}
	info := fileZeroDataInfo{FileOffset: off, BeyondFinalZero: off + length}
	var ret uint32
	r1, _, err := procDeviceIoControl.Call(
		f.Fd(), fsctlSetZeroData,
		uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info),
		0, 0,
		uintptr(unsafe.Pointer(&ret)), 0,
	)
	if r1 == 0 {
		if e, ok := err.(syscall.Errno); ok && e != 0 {
			return e
		}
		if err != nil && err != syscall.Errno(0) {
			return err
		}
		return syscall.EINVAL
	}
	return nil
}

// fileAllocatedBytes reports how much disk space the file actually occupies.
func fileAllocatedBytes(f *os.File) (int64, bool) {
	var info fileStandardInfo
	r1, _, _ := procGetFileInformationByHandleEx.Call(
		f.Fd(), 1, // FileStandardInfo
		uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info),
	)
	if r1 == 0 {
		return 0, false
	}
	return info.AllocationSize, true
}
