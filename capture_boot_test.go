package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// The dashboard's "Capture using <image>" boot choice starts Windows PE in
// capture mode once, for one computer.
func TestBootChoiceCapture(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Windows 10")
	writeTree(t, dir, map[string]string{"sources/boot.wim": "wim", "bootmgr": "m", "boot/bcd": "b", "boot/boot.sdi": "s"})
	a := newFolderApp(t)
	a.st.Config.IPs = []string{"192.0.2.1"}
	img, err := a.addISO(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/boot", strings.NewReader(body))
		a.hBootTarget(rec, req)
		return rec
	}
	mac := "aa:bb:cc:dd:ee:01"
	if rec := post(`{"mac":"` + mac + `","image":"capture:nope"}`); rec.Code != 400 {
		t.Fatalf("unknown image: %d", rec.Code)
	}
	if rec := post(`{"mac":"` + mac + `","image":"capture:` + img.ID + `","remember":true}`); rec.Code != 400 {
		t.Fatalf("remember must be refused: %d", rec.Code)
	}
	if rec := post(`{"image":"capture:` + img.ID + `"}`); rec.Code != 400 {
		t.Fatalf("a computer is required: %d", rec.Code)
	}
	if rec := post(`{"mac":"` + mac + `","image":"capture:` + img.ID + `"}`); rec.Code != 200 {
		t.Fatalf("capture choice: %d %s", rec.Code, rec.Body)
	}
	get := func() string {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/menu.ipxe?mac="+mac+"&arch=bios", nil)
		req.Host = "192.0.2.1:8080"
		a.hMenu(rec, req)
		return rec.Body.String()
	}
	first := get()
	if !strings.Contains(first, "capture=1") || strings.Contains(first, "choose --default") {
		t.Fatalf("first boot should go straight to capture mode:\n%s", first)
	}
	if second := get(); strings.Contains(second, "capture=1") && !strings.Contains(second, "choose --default") {
		t.Fatal("the capture choice must be used only once")
	}
}
