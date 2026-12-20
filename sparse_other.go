//go:build !windows

package main

import "os"

// Unix filesystems create sparse files when a file is extended with Truncate,
// so no extra platform calls are needed there.
func makeFileSparse(f *os.File) error                { return nil }
func zeroFileRange(f *os.File, off, len int64) error { return nil }
func fileAllocatedBytes(f *os.File) (int64, bool)    { return 0, false }
