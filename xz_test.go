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

// The x86 filter, on real program code (this test program).
func TestXZDecodeX86(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		if py, err = exec.LookPath("python"); err != nil {
			t.Skip("no Python to make test data")
		}
	}
	want, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(want) > 4<<20 {
		want = want[:4<<20]
	}
	dir := t.TempDir()
	for _, n := range []int{0, 3, 5, 6, len(want)} {
		for _, start := range []string{"", ",'start_offset':4096"} {
			if err := os.WriteFile(dir+"/in", want[len(want)/2:][:min(n, len(want)/2)], 0o644); err != nil {
				t.Fatal(err)
			}
			script := "import lzma,sys;d=open(sys.argv[1],'rb').read();open(sys.argv[2],'wb').write(lzma.compress(d,filters=[{'id':lzma.FILTER_X86" + start + "},{'id':lzma.FILTER_LZMA2,'preset':1}]))"
			if out, err := exec.Command(py, "-c", script, dir+"/in", dir+"/out.xz").CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
			xz, _ := os.ReadFile(dir + "/out.xz")
			got, err := xzDecode(xz)
			if err != nil {
				t.Fatal(n, start, err)
			}
			if in, _ := os.ReadFile(dir + "/in"); !bytes.Equal(got, in) {
				t.Fatalf("%d bytes%s: decoded data differs", n, start)
			}
		}
	}
}

// Large files consist of parts that each start with an empty dictionary. The
// first part here has an odd length and ends in 0xff, so a decoder that carries
// its position or last byte over goes wrong.
func TestLZMA2DictionaryReset(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		if py, err = exec.LookPath("python"); err != nil {
			t.Skip("no Python to make test data")
		}
	}
	a := append(bytes.Repeat([]byte("first part "), 101), 0xff)
	a = append(a, 0xff, 0xff)
	b := bytes.Repeat([]byte("the second part, "), 200)
	dir := t.TempDir()
	os.WriteFile(dir+"/a", a, 0o644)
	os.WriteFile(dir+"/b", b, 0o644)
	script := "import lzma,sys\nf=[{'id':lzma.FILTER_LZMA2,'preset':6}]\nc=lambda p:lzma.compress(open(p,'rb').read(),lzma.FORMAT_RAW,filters=f)\nopen(sys.argv[3],'wb').write(c(sys.argv[1])[:-1]+c(sys.argv[2]))"
	if out, err := exec.Command(py, "-c", script, dir+"/a", dir+"/b", dir+"/out").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	src, _ := os.ReadFile(dir + "/out")
	var got []byte
	if _, err := lzma2Decode(src, &got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, append(a, b...)) {
		t.Fatal("decoded data differs")
	}
}
