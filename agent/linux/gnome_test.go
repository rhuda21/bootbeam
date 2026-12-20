package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGnomeUserPicksDesktopUser(t *testing.T) {
	root := t.TempDir()
	for _, n := range []string{"0", "42", "1000", "1001", "abc"} {
		os.MkdirAll(filepath.Join(root, n), 0o755)
	}
	if _, _, ok := gnomeUser(root); ok {
		t.Fatal("no session bus yet, nothing should be found")
	}
	for _, n := range []string{"0", "42", "1001"} {
		os.WriteFile(filepath.Join(root, n, "bus"), nil, 0o600)
	}
	uid, dir, ok := gnomeUser(root)
	if !ok || uid != 1001 || dir != filepath.Join(root, "1001") {
		t.Fatalf("got %d %q %v; want the normal user 1001, not root or gdm", uid, dir, ok)
	}
	os.RemoveAll(filepath.Join(root, "1001"))
	if uid, _, _ := gnomeUser(root); uid != 42 {
		t.Fatalf("with only a system account left got %d", uid)
	}
}

// A shell script stands in for the Python helper: it reports a ready screen,
// leaves one good and one half-written picture and records what it is sent.
const fakeHelper = `
frames="$1"
mkdir -p "$frames"
printf '\377\330\377\300\000\021\010\000\310\000\240\003\001\021\000\002\021\001\003\021\001\377\331' > "$frames/f00001.jpg"
printf '\377\330\377\300half' > "$frames/f00002.jpg"
touch -d '2020-01-01' "$frames/f00001.jpg"
echo '{"event":"ready","w":160,"h":200}'
cat > "$frames/../input.log"
`

func TestGnomeHelperPlumbing(t *testing.T) {
	oldPy, oldI, oldD, oldR, oldW, oldRetry, oldG := gnomeHelperPy, gnomeInterp, gnomeDropUID, gnomeRunRoot, gnomeWorkDir, gnomeRetry, gnome
	defer func() {
		gnomeHelperPy, gnomeInterp, gnomeDropUID, gnomeRunRoot, gnomeWorkDir, gnomeRetry, gnome = oldPy, oldI, oldD, oldR, oldW, oldRetry, oldG
	}()
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "bin")
	os.MkdirAll(bin, 0o755)
	os.WriteFile(filepath.Join(bin, "gst-launch-1.0"), []byte("#!/bin/sh\n"), 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	root := filepath.Join(tmp, "run", "user")
	os.MkdirAll(filepath.Join(root, "1000"), 0o755)
	os.WriteFile(filepath.Join(root, "1000", "bus"), nil, 0o600)
	gnomeHelperPy, gnomeInterp, gnomeDropUID = fakeHelper, "sh", false
	gnomeRunRoot, gnomeWorkDir, gnomeRetry, gnome = root, filepath.Join(tmp, "work"), time.Time{}, nil

	ensureGnome()
	deadline := time.Now().Add(5 * time.Second)
	for !gnomeReady() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !gnomeReady() {
		t.Fatal("helper never became ready")
	}
	if w, h := gnomeSize(); w != 160 || h != 200 {
		t.Fatalf("size %dx%d", w, h)
	}
	jpg, err := gnomeFrame()
	if err != nil || len(jpg) < 4 || jpg[len(jpg)-1] != 0xd9 {
		t.Fatalf("frame: %v len %d (must skip the half-written newer file)", err, len(jpg))
	}

	for _, c := range []command{
		{Type: "click", X: 5, Y: 6, Button: "right"},
		{Type: "wheel", X: 1, Y: 2, Amount: 3},
		{Type: "key", Key: "Enter"},
		{Type: "text", Text: "a\u00e9"},
	} {
		if err := gnomeInput(c); err != nil {
			t.Fatalf("%s: %v", c.Type, err)
		}
	}
	if err := gnomeInput(command{Type: "key", Key: "nosuchkey"}); err == nil {
		t.Error("an unknown key must be an error")
	}
	gnome.in.Close() // end of input makes the fake helper finish and write its log
	var log string
	for i := 0; i < 100; i++ {
		b, _ := os.ReadFile(filepath.Join(root, "1000", "input.log"))
		if log = string(b); strings.Count(log, `"keysym":233`) == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, want := range []string{
		`{"op":"move","x":5,"y":6}`, `{"button":"right","down":true,"op":"button"}`, `{"button":"right","down":false,"op":"button"}`,
		`{"op":"axis","steps":-3}`, `{"down":true,"keysym":65293,"op":"key"}`, `"keysym":97`, `{"down":false,"keysym":233,"op":"key"}`,
	} {
		if !strings.Contains(log, want) {
			t.Errorf("helper never received %s\n%s", want, log)
		}
	}
}
