package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

// A fake "spectacle" that writes a PNG where it is told to.
func TestShotBackendSpectacle(t *testing.T) {
	dir := t.TempDir()
	img := image.NewRGBA(image.Rect(0, 0, 40, 30))
	for y := 0; y < 30; y++ {
		for x := 0; x < 40; x++ {
			img.Set(x, y, color.RGBA{200, 30, 30, 255})
		}
	}
	var pngBuf bytes.Buffer
	png.Encode(&pngBuf, img)
	os.WriteFile(filepath.Join(dir, "shot.png"), pngBuf.Bytes(), 0o644)
	script := "#!/bin/sh\n[ \"$1\" = -b ] && [ \"$2\" = -n ] && [ \"$3\" = -f ] && [ \"$4\" = -o ] || exit 3\ncp " + filepath.Join(dir, "shot.png") + " \"$5\"\n"
	os.WriteFile(filepath.Join(dir, "spectacle"), []byte(script), 0o755)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	r := &wlRuntime{runtime: dir}
	b, capture, err := newShotBackend(r)
	if err != nil {
		t.Fatal(err)
	}
	if capture != "screenshot-spectacle" || b.hasInput() {
		t.Fatalf("capture %q input %v", capture, b.hasInput())
	}
	jpg, w, h, err := b.Capture(1280, 60)
	if err != nil || w != 40 || h != 30 || len(jpg) < 100 {
		t.Fatalf("capture: %v %dx%d %d bytes", err, w, h, len(jpg))
	}
	if b.Move(1, 1) == nil {
		t.Fatal("this backend has no input of its own")
	}
}

func TestShotBackendNoTool(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, _, err := newShotBackend(&wlRuntime{runtime: t.TempDir()}); err == nil {
		t.Fatal("expected an error without any screenshot tool")
	}
}

func TestShotBackendFallsBackToPortal(t *testing.T) {
	portal := startFakePortal(t, false)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+portal.busPath)
	t.Setenv("PATH", t.TempDir())
	r := &wlRuntime{runtime: portal.dir}
	b := &shotBackend{r: r, tool: "spectacle"}
	jpg, w, h, err := b.Capture(1280, 95)
	if err != nil {
		t.Fatalf("portal fallback: %v", err)
	}
	if b.tool != "portal" || w != 64 || h != 32 || len(jpg) < 100 {
		t.Fatalf("fallback result: tool=%q %dx%d %d bytes", b.tool, w, h, len(jpg))
	}
	if err := portal.serverErr(); err != nil {
		t.Fatal(err)
	}
	b.Close()
}
