package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestImagePATCHLoadRAM(t *testing.T) {
	direct := &Image{ID: "mystery", Name: "Mystery", Mode: "sanboot", Distro: "Unrecognized"}
	a := newWindowsTestApp(t, direct)

	patch := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		a.hImage(rec, httptest.NewRequest(http.MethodPatch, "/api/images/mystery", bytes.NewBufferString(body)))
		return rec
	}

	if rec := patch(`{"loadRam":true}`); rec.Code != http.StatusOK || !direct.LoadRAM {
		t.Fatalf("enable loadRam: status = %d, LoadRAM = %v, body %q", rec.Code, direct.LoadRAM, rec.Body.String())
	}
	if rec := patch(`{"loadRam":false}`); rec.Code != http.StatusOK || direct.LoadRAM {
		t.Fatalf("disable loadRam: status = %d, LoadRAM = %v, body %q", rec.Code, direct.LoadRAM, rec.Body.String())
	}

	for _, tc := range []struct {
		name string
		im   *Image
	}{
		{"linux", &Image{ID: "mystery", Mode: "linux"}},
		{"folder", &Image{ID: "mystery", Mode: "sanboot", Folder: true}},
	} {
		a := newWindowsTestApp(t, tc.im)
		rec := httptest.NewRecorder()
		a.hImage(rec, httptest.NewRequest(http.MethodPatch, "/api/images/mystery", bytes.NewBufferString(`{"loadRam":true}`)))
		if rec.Code != http.StatusBadRequest || tc.im.LoadRAM {
			t.Fatalf("%s: status = %d, LoadRAM = %v, want 400 and false", tc.name, rec.Code, tc.im.LoadRAM)
		}
	}
}

func TestUnrecognizedLoadRAMBoot(t *testing.T) {
	direct := &Image{ID: "direct", Name: "Mystery direct", Mode: "sanboot", Distro: "Unrecognized", Size: 10 << 20}
	ram := &Image{ID: "ram", Name: "Mystery RAM", Mode: "sanboot", Distro: "Unrecognized", Size: 10 << 20, LoadRAM: true}
	a := &App{dir: t.TempDir(), st: state{Images: []*Image{direct, ram}}, subs: map[chan struct{}]bool{}}
	base := "http://192.168.10.1:8080"

	var b strings.Builder
	if !a.writeImageBoot(&b, direct, base) {
		t.Fatal("direct boot was not written")
	}
	if boot := b.String(); !strings.Contains(boot, "sanboot "+base+"/iso/direct.iso") || strings.Contains(boot, "/memdisk") {
		t.Fatalf("direct boot should use sanboot:\n%s", boot)
	}
	if label := a.imageLabel(direct); !strings.Contains(label, "experimental") {
		t.Fatalf("direct label = %q, want experimental", label)
	}
	if ok, why := secureBootOK(direct); !ok {
		t.Fatalf("direct sanboot should be allowed with Secure Boot: %s", why)
	}

	b.Reset()
	if !a.writeImageBoot(&b, ram, base) {
		t.Fatal("RAM boot was not written")
	}
	boot := b.String()
	if !strings.Contains(boot, "initrd "+base+"/iso/ram.iso") || !strings.Contains(boot, "chain "+base+"/memdisk iso raw") || strings.Contains(boot, "sanboot") {
		t.Fatalf("RAM boot should use memdisk:\n%s", boot)
	}
	if label := a.imageLabel(ram); !strings.Contains(label, "loads the ISO into RAM") {
		t.Fatalf("RAM label = %q, want loads the ISO into RAM", label)
	}
	if ok, why := secureBootOK(ram); ok || !strings.Contains(why, "Secure Boot") {
		t.Fatalf("RAM memdisk should not be allowed with Secure Boot: ok=%v why=%q", ok, why)
	}
}
