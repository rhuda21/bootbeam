package main

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// buildSquash makes a SquashFS image with mksquashfs (skipped when the tool is
// not installed) holding files of every shape the reader has to handle.
func buildSquash(t *testing.T, comp string) (string, map[string][]byte) {
	t.Helper()
	tool, err := exec.LookPath("mksquashfs")
	if err != nil {
		t.Skip("mksquashfs is not installed")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	want := map[string][]byte{}
	rng := rand.New(rand.NewSource(7))
	put := func(rel string, data []byte) {
		p := filepath.Join(src, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		want[rel] = data
	}
	random := func(n int) []byte {
		b := make([]byte, n)
		rng.Read(b)
		return b
	}
	put("small.txt", []byte("hello squashfs\n"))
	put("empty", nil)
	put("a/b/c/deep.bin", random(5000))
	put("big.bin", random(300_000))                                     // several 128 KB blocks plus a tail
	put("text.txt", bytes.Repeat([]byte("compressible line\n"), 20000)) // compresses well
	put("exact.bin", random(131072*2))                                  // whole blocks, no tail
	for i := 0; i < 3000; i++ {                                         // a directory bigger than one metadata block
		put(fmt.Sprintf("many/file-with-a-long-name-%05d.dat", i), []byte(fmt.Sprintf("n%d", i)))
	}
	if err := os.Symlink("small.txt", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}
	img := filepath.Join(dir, "t.squashfs")
	out, err := exec.Command(tool, src, img, "-comp", comp, "-noappend", "-quiet", "-no-progress").CombinedOutput()
	if err != nil {
		t.Skipf("mksquashfs -comp %s failed: %v %s", comp, err, out)
	}
	return img, want
}

func TestSquashFS(t *testing.T) {
	for _, comp := range []string{"gzip", "zstd"} {
		t.Run(comp, func(t *testing.T) {
			img, want := buildSquash(t, comp)
			f, err := os.Open(img)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			st, _ := f.Stat()
			s, err := openSquashFS(f, st.Size())
			if err != nil {
				t.Fatal(err)
			}
			for rel, data := range want {
				got, err := s.readFile(rel, 1<<30)
				if err != nil {
					t.Fatalf("%s: %v", rel, err)
				}
				if !bytes.Equal(got, data) {
					t.Fatalf("%s: content differs (%d vs %d bytes)", rel, len(got), len(data))
				}
			}
			names, err := s.list("many")
			if err != nil || len(names) != 3000 {
				t.Fatalf("list many: %d entries, %v", len(names), err)
			}
			top, _ := s.list("/")
			if len(top) != 8 { // a big.bin empty exact.bin link many small.txt text.txt
				t.Fatalf("top level: %v", top)
			}
			in, err := s.lookup("link")
			if err != nil || !in.isSym() || in.target != "small.txt" {
				t.Fatalf("symlink: %+v %v", in, err)
			}
			if _, err := s.lookup("a/missing"); err == nil {
				t.Fatal("a missing path was found")
			}
			if _, err := s.readFile("big.bin", 1000); err == nil {
				t.Fatal("the size limit was not applied")
			}
		})
	}
}

func TestSquashFSRejects(t *testing.T) {
	if _, err := openSquashFS(bytes.NewReader(make([]byte, 200)), 200); err == nil {
		t.Fatal("zeros were accepted")
	}
}
