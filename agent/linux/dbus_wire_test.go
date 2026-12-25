package main

import (
	"bufio"
	"bytes"
	"os/exec"
	"strings"
	"testing"
)

// The bytes are written out by hand from the D-Bus specification: a test that
// only reads what our own writer made cannot notice a mistake they share.
func TestDBusStringWireFormat(t *testing.T) {
	want := []byte("\x05\x00\x00\x00hello\x00" + "\x00\x00" + "\x00\x00\x00\x00\x00")
	var w dbusWriter
	w.str("hello")
	w.str("")
	if !bytes.Equal(w.b, want) {
		t.Fatalf("wrote %q, want %q", w.b, want)
	}
	r := dbusReader{b: want}
	for _, s := range []string{"hello", ""} {
		if got, err := r.str(); err != nil || got != s {
			t.Fatalf("read %q (%v), want %q", got, err, s)
		}
	}
	for _, bad := range []string{"\x05\x00\x00\x00hello", "\xff\xff\xff\xffhello\x00", "\x04\x00\x00\x00hello\x00"} {
		if _, err := (&dbusReader{b: []byte(bad)}).str(); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

// A real message bus checks everything the client sends.
func TestDBusRealDaemon(t *testing.T) {
	exe, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("no dbus-daemon here")
	}
	path := t.TempDir() + "/bus"
	cmd := exec.Command(exe, "--session", "--nofork", "--print-address", "--address=unix:path="+path)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	if ln, err := bufio.NewReader(out).ReadString('\n'); err != nil {
		t.Skipf("dbus-daemon did not start: %q %v", ln, err)
	}
	d, err := dialDBus(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.dbusHello(); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.dbusNameHasOwner("org.freedesktop.DBus"); err != nil || !ok {
		t.Errorf("the bus itself: %v %v", ok, err)
	}
	if ok, err := d.dbusNameHasOwner(shellShot); err != nil || ok {
		t.Errorf("a name nobody owns: %v %v", ok, err)
	}
	if err := d.addMatch("type='signal',interface='org.example.Test'"); err != nil {
		t.Error(err)
	}
	if _, err := d.dbusCall(shellShot, shellShotObj, shellShot, "Screenshot", "bbs", func(w *dbusWriter) {
		w.u32(1)
		w.u32(0)
		w.str("/tmp/x.png")
	}, nil); err == nil || !strings.Contains(err.Error(), "org.freedesktop.DBus.Error") {
		t.Errorf("calling a missing service: %v", err)
	}
	if d.isDead() {
		t.Error("the bus closed the connection")
	}
}
