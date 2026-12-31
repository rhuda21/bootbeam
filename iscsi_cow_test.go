package main

import (
	"bytes"
	"math/rand"
	"path/filepath"
	"testing"
)

// Random writes through an overlay must read back correctly, also after the
// overlay file is closed and opened again, and must never touch the base.
func TestCOWDiskWrites(t *testing.T) {
	const size = 8<<20 + 512
	dir := t.TempDir()
	base, overlay := filepath.Join(dir, "base.vhd"), filepath.Join(dir, "o", "525400000001.cow")
	if err := createDiskImage(base, size, diskFormatVHDFixed); err != nil {
		t.Fatal(err)
	}
	want := make([]byte, size)
	rnd := rand.New(rand.NewSource(1))
	rnd.Read(want[:3<<20])
	img, err := openDiskImage(base, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := img.WriteAt(want[:3<<20], 0); err != nil {
		t.Fatal(err)
	}
	img.Close()
	original := append([]byte(nil), want...)

	open := func() *cowDisk {
		d, err := openCOWDisk(base, overlay, size)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	check := func(d *cowDisk, when string) {
		t.Helper()
		got := make([]byte, size)
		if _, err := d.ReadAt(got, 0); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s: wrong data (%v)", when, err)
		}
	}
	d := open()
	for i := 0; i < 60; i++ {
		n := (1 + rnd.Intn(700)) * 512
		off := rnd.Intn((size-n)/512+1) * 512
		p := make([]byte, n)
		rnd.Read(p)
		if w, err := d.WriteAt(p, int64(off)); err != nil || w != n {
			t.Fatalf("write %d at %d: %d, %v", n, off, w, err)
		}
		copy(want[off:], p)
		if i%20 == 0 {
			check(d, "while open")
		}
	}
	check(d, "after writing")
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	d = open()
	check(d, "after reopening")
	d.Close()

	img, err = openDiskImage(base, false)
	if err != nil {
		t.Fatal(err)
	}
	defer img.Close()
	got := make([]byte, size)
	if _, err := img.ReadAt(got, 0); err != nil || !bytes.Equal(got, original) {
		t.Fatalf("the base image changed (%v)", err)
	}
}
