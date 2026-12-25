package main

import (
	"bytes"
	"os"
	"os/exec"
	"testing"
)

func TestXZDecode(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3 to make test data")
	}
	var sample bytes.Buffer
	for i := 0; i < 4000; i++ {
		sample.WriteString("Bootbeam serves installers; line ")
		sample.WriteByte(byte('a' + i%26))
		sample.WriteString(string(rune('0' + i%10)))
		sample.WriteString("\n")
	}
	rnd := make([]byte, 70000) // incompressible: stored chunks
	x := uint32(12345)
	for i := range rnd {
		x = x*1664525 + 1013904223
		rnd[i] = byte(x >> 24)
	}
	sample.Write(rnd)
	// Real, varied data (the test program itself) exercises every distance slot.
	if self, err := os.ReadFile(os.Args[0]); err == nil {
		if len(self) > 3<<20 {
			self = self[:3<<20]
		}
		sample.Write(self)
	}
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/in", sample.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, check := range []string{"CHECK_CRC32", "CHECK_CRC64", "CHECK_NONE"} {
		script := "import lzma,sys;d=open(sys.argv[1],'rb').read();open(sys.argv[2],'wb').write(lzma.compress(d,check=lzma." + check + ",preset=6))"
		if out, err := exec.Command(py, "-c", script, dir+"/in", dir+"/out.xz").CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		xz, _ := os.ReadFile(dir + "/out.xz")
		got, err := xzDecode(xz)
		if err != nil {
			t.Fatal(check, err)
		}
		if !bytes.Equal(got, sample.Bytes()) {
			t.Fatalf("%s: decoded data differs (%d vs %d bytes)", check, len(got), sample.Len())
		}
	}
}
