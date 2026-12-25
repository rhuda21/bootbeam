package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func newWindowsTestApp(t *testing.T, images ...*Image) *App {
	t.Helper()
	return &App{
		dir:  t.TempDir(),
		st:   state{Images: images},
		subs: map[chan struct{}]bool{},
	}
}

func TestDriverPlanAllowsWinnt32(t *testing.T) {
	dir := t.TempDir()
	setDir := filepath.Join(dir, "drivers", "TestNIC")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"netfoo.inf": "[Version]\nClass=Net\n",
		"netfoo.sys": "driver",
	} {
		if err := os.WriteFile(filepath.Join(setDir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	a := &App{
		dir:  dir,
		st:   state{Config: Config{DriversAll: true}},
		subs: map[chan struct{}]bool{},
	}
	for _, tc := range []struct {
		name string
		im   *Image
		want bool
	}{
		{"wimboot", &Image{Mode: "wimboot", Drivers: true}, true},
		{"winnt32", &Image{Mode: "winnt32", Drivers: true}, true},
		{"winnt32 off", &Image{Mode: "winnt32", Drivers: false}, false},
		{"linux", &Image{Mode: "linux", Drivers: true}, false},
		{"memdisk", &Image{Mode: "memdisk", Drivers: true}, false},
		{"nil", nil, false},
	} {
		plan := a.driverPlanFor(tc.im)
		if got := plan != nil; got != tc.want {
			t.Fatalf("%s: driverPlanFor returned plan=%v, want %v", tc.name, got, tc.want)
		}
		if tc.want {
			if plan.Files != 2 || len(plan.Groups) != 1 {
				t.Fatalf("%s: plan = %d folders, %d files, want 1 folder, 2 files", tc.name, len(plan.Groups), plan.Files)
			}
		}
	}
}

func TestImagePATCHDriversAllowsWindowsImages(t *testing.T) {
	for _, tc := range []struct {
		mode string
		ok   bool
	}{
		{"wimboot", true},
		{"winnt32", true},
		{"linux", false},
	} {
		im := &Image{ID: "img", Mode: tc.mode}
		a := newWindowsTestApp(t, im)
		req := httptest.NewRequest(http.MethodPatch, "/api/images/img", bytes.NewBufferString(`{"drivers":true}`))
		rec := httptest.NewRecorder()
		a.hImage(rec, req)
		if tc.ok {
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: status = %d, body %q", tc.mode, rec.Code, rec.Body.String())
			}
			if !im.Drivers {
				t.Fatalf("%s: Drivers was not enabled", tc.mode)
			}
		} else {
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s: status = %d, want 400", tc.mode, rec.Code)
			}
			if im.Drivers {
				t.Fatalf("%s: Drivers should stay off", tc.mode)
			}
		}
	}
}

func TestImagePATCHXPDrivers(t *testing.T) {
	for _, tc := range []struct {
		name string
		im   *Image
		ok   bool
	}{
		{"winnt32 x86", &Image{ID: "img", Mode: "winnt32", Arch: "x86"}, true},
		{"winnt32 unset arch", &Image{ID: "img", Mode: "winnt32"}, true},
		{"winnt32 amd64", &Image{ID: "img", Mode: "winnt32", Arch: "amd64"}, true},
		{"winnt32 arm64", &Image{ID: "img", Mode: "winnt32", Arch: "arm64"}, false},
		{"wimboot x86", &Image{ID: "img", Mode: "wimboot", Arch: "x86"}, false},
		{"linux", &Image{ID: "img", Mode: "linux"}, false},
	} {
		a := newWindowsTestApp(t, tc.im)
		rec := httptest.NewRecorder()
		a.hImage(rec, httptest.NewRequest(http.MethodPatch, "/api/images/img", bytes.NewBufferString(`{"xpDrivers":true}`)))
		if tc.ok {
			if rec.Code != http.StatusOK || !tc.im.XPDrivers {
				t.Fatalf("%s: status = %d, XPDrivers = %v, body %q", tc.name, rec.Code, tc.im.XPDrivers, rec.Body.String())
			}
		} else {
			if rec.Code != http.StatusBadRequest || tc.im.XPDrivers {
				t.Fatalf("%s: status = %d, XPDrivers = %v, want 400 and false", tc.name, rec.Code, tc.im.XPDrivers)
			}
		}
		// Turning it off is accepted for every image.
		rec = httptest.NewRecorder()
		a.hImage(rec, httptest.NewRequest(http.MethodPatch, "/api/images/img", bytes.NewBufferString(`{"xpDrivers":false}`)))
		if rec.Code != http.StatusOK || tc.im.XPDrivers {
			t.Fatalf("%s: turning off: status = %d, XPDrivers = %v", tc.name, rec.Code, tc.im.XPDrivers)
		}
	}
}

func TestImagePATCHPEImageOnlyForWinnt32(t *testing.T) {
	pe := &Image{ID: "pe", Mode: "wimboot", Arch: "x86", Wim: []wimFile{{Name: "boot.wim"}}}
	for _, tc := range []struct {
		name string
		mode string
		ok   bool
	}{
		{"winnt32", "winnt32", true},
		{"wimboot", "wimboot", false},
		{"linux", "linux", false},
	} {
		im := &Image{ID: "img", Mode: tc.mode, Arch: "x86"}
		a := newWindowsTestApp(t, im, pe)
		rec := httptest.NewRecorder()
		a.hImage(rec, httptest.NewRequest(http.MethodPatch, "/api/images/img", bytes.NewBufferString(`{"peImage":"pe"}`)))
		if tc.ok {
			if rec.Code != http.StatusOK || im.PEImage != "pe" {
				t.Fatalf("%s: status = %d, PEImage = %q, body %q", tc.name, rec.Code, im.PEImage, rec.Body.String())
			}
		} else {
			if rec.Code != http.StatusBadRequest || im.PEImage != "" {
				t.Fatalf("%s: status = %d, PEImage = %q, want 400 and empty", tc.name, rec.Code, im.PEImage)
			}
		}
	}
}

func TestXPDriverLoaderScript(t *testing.T) {
	// The old post-connect loader read the ISO from the share. It cannot help
	// when Windows PE has no network driver, so it must be gone.
	var b strings.Builder
	writeWinnt32Batch(&b, `%DRV%\i386`, true)
	bat := b.String()
	for _, want := range []string{
		`:loadxpd`,
		`:loadxpdinf`,
		`if /i not "%PROCESSOR_ARCHITECTURE%"=="x86" if /i not "%PROCESSOR_ARCHITECTURE%"=="AMD64" exit /b 0`,
		`set "BB_XPDCAB=%SystemRoot%\System32\` + xpdCabName + `"`,
		`if not exist "%BB_XPDCAB%" exit /b 0`,
		`if exist "%BB_XPD%" rd /s /q "%BB_XPD%" >nul 2>&1`,
		`mkdir "%BB_XPD%" >nul 2>&1`,
		`expand "%BB_XPDCAB%" -F:* "%BB_XPD%" >nul 2>&1`,
		`del "%BB_XPDCAB%" >nul 2>&1`,
		`if not exist "%BB_XPD%\*.inf" exit /b 0`,
		`for %%F in ("%BB_XPD%\*.inf") do call :loadxpdinf "%%~F"`,
		`if /i not "%BB_XCLASS%"=="Net" if /i not "%BB_XCLASS%"=="SCSIAdapter" if /i not "%BB_XCLASS%"=="HDC" exit /b 0`,
		`drvload "%BB_XINF%" >nul 2>&1`,
	} {
		if !strings.Contains(bat, want) {
			t.Fatalf("install.bat missing %q:\n%s", want, bat)
		}
	}
	for _, bad := range []string{
		`:loadxpdrivers`,
		`call :loadxpdrivers`,
		`%SRC%\net*.in_`,
		`expand -r`,
		`expand -f:*.sys`,
		`"%BB_XPD%\"`,
	} {
		if strings.Contains(bat, bad) {
			t.Fatalf("install.bat still contains %q", bad)
		}
	}

	// The loader runs before wpeinit, so it does not need the network.
	for _, tc := range []struct {
		name string
		im   *Image
		want bool
	}{
		{"x86 off", &Image{ID: "xp", Mode: "winnt32", Arch: "x86"}, false},
		{"x86 on", &Image{ID: "xp", Mode: "winnt32", Arch: "x86", XPDrivers: true}, true},
		{"amd64 on", &Image{ID: "xp64", Mode: "winnt32", Arch: "amd64", XPDrivers: true}, true},
		{"arm64 on", &Image{ID: "xp", Mode: "winnt32", Arch: "arm64", XPDrivers: true}, false},
		{"no arch on", &Image{ID: "xp", Mode: "winnt32", XPDrivers: true}, true},
	} {
		im := tc.im
		im.Share = `\\server\share`
		var pe *Image
		if im.Arch == "amd64" {
			pe = &Image{ID: "w7x64", Name: "Windows 7 x64", Mode: "wimboot", Arch: "amd64", Wim: []wimFile{{Name: "boot.wim", Path: "sources/boot.wim"}}}
		} else {
			pe = &Image{ID: "w7", Name: "Windows 7 x86", Mode: "wimboot", Arch: "x86", Wim: []wimFile{{Name: "boot.wim", Path: "sources/boot.wim"}}}
		}
		a := newWindowsTestApp(t, im, pe)
		script, _ := a.winpeScripts(im, "")
		if got := strings.Contains(script, "call :loadxpd\r\n"); got != tc.want {
			t.Fatalf("%s: has call :loadxpd = %v, want %v", tc.name, got, tc.want)
		}
		if got := strings.Contains(script, ":loadxpdinf"); got != tc.want {
			t.Fatalf("%s: has :loadxpdinf = %v, want %v", tc.name, got, tc.want)
		}
		if !tc.want {
			if strings.Contains(script, "xpd") {
				t.Fatalf("%s: script mentions xpd when the option is off:\n%s", tc.name, script)
			}
			continue
		}
		call := strings.Index(script, "call :loadxpd\r\n")
		wpeinit := strings.Index(script, "wpeinit.exe")
		if call < 0 || wpeinit < 0 || call > wpeinit {
			t.Fatalf("%s: call :loadxpd must come before wpeinit (call=%d wpeinit=%d)", tc.name, call, wpeinit)
		}
		if strings.Contains(script, "%BB_XPD%\\\"") {
			t.Fatalf("%s: install.bat passes a trailing backslash inside quotes to expand.exe", tc.name)
		}
		srcDir := "i386"
		if im.Arch == "amd64" {
			srcDir = "amd64"
		}
		if !strings.Contains(script, `set "SRC=%DRV%\`+srcDir+`"`) {
			t.Fatalf("%s: winnt32 source is not the %s folder", tc.name, srcDir)
		}

		var boot strings.Builder
		if !a.writeImageBoot(&boot, im, "http://192.168.1.5:8080") {
			t.Fatalf("%s: writeImageBoot rejected image", tc.name)
		}
		bt := boot.String()
		line := "imgfetch --name " + xpdCabName + " http://192.168.1.5:8080/winpe/" + im.ID + "/xpd.cab " + xpdCabName
		if !strings.Contains(bt, line) {
			t.Fatalf("%s: boot script missing %q:\n%s", tc.name, line, bt)
		}
		if strings.Contains(bt, line+" || goto failed") {
			t.Fatalf("%s: a missing driver bundle must not stop the PE boot", tc.name)
		}
	}
}

func TestWinPEXPDCabRouteNeedsEnabledImage(t *testing.T) {
	for _, tc := range []struct {
		name string
		im   *Image
	}{
		{"off", &Image{ID: "xp", Mode: "winnt32", Arch: "x86"}},
		{"arm64", &Image{ID: "xp", Mode: "winnt32", Arch: "arm64", XPDrivers: true}},
		{"wimboot", &Image{ID: "xp", Mode: "wimboot", Arch: "x86", XPDrivers: true}},
	} {
		a := newWindowsTestApp(t, tc.im)
		rec := httptest.NewRecorder()
		a.hWinPE(rec, httptest.NewRequest(http.MethodGet, "/winpe/"+tc.im.ID+"/xpd.cab", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s: status = %d, want 404", tc.name, rec.Code)
		}
	}
}

func TestPERankPrefersWindows7(t *testing.T) {
	order := []string{"Windows 7 x86", "Windows 8 x86", "Windows 8.1 x86", "Windows Vista x86", "Windows 11 x64", "Windows 10 x64"}
	for i := 0; i < len(order); i++ {
		for j := i + 1; j < len(order); j++ {
			if peRank(order[i]) < peRank(order[j]) {
				t.Fatalf("peRank(%q) = %d, want at least peRank(%q) = %d", order[i], peRank(order[i]), order[j], peRank(order[j]))
			}
		}
	}
}

func TestPESourceAndRecommendation(t *testing.T) {
	xp := &Image{ID: "xp", Mode: "winnt32", Arch: "x86"}
	w8 := &Image{ID: "w8", Name: "Windows 8 x86", Mode: "wimboot", Arch: "x86", Wim: []wimFile{{Name: "boot.wim"}}}
	w7 := &Image{ID: "w7", Name: "Windows 7 x86", Mode: "wimboot", Arch: "x86", Wim: []wimFile{{Name: "boot.wim"}}}
	x64 := &Image{ID: "w10", Name: "Windows 10 x64", Mode: "wimboot", Arch: "amd64", Wim: []wimFile{{Name: "boot.wim"}}}
	a := newWindowsTestApp(t, xp, w8, w7, x64)

	rec := a.peRecommendedFor(xp)
	if rec == nil || rec.ID != w7.ID {
		t.Fatalf("recommended PE = %#v, want %s (32-bit Windows 7)", rec, w7.ID)
	}
	got, err := a.peSourceFor(xp)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != w7.ID {
		t.Fatalf("auto-selected PE = %s, want %s", got.ID, w7.ID)
	}

	xp.PEImage = w8.ID
	got, err = a.peSourceFor(xp)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != w8.ID {
		t.Fatalf("explicit PE = %s, want %s", got.ID, w8.ID)
	}
	if rec := a.peRecommendedFor(xp); rec == nil || rec.ID != w7.ID {
		t.Fatalf("recommendation changed with explicit choice: %#v", rec)
	}

	xp.PEImage = "gone"
	if _, err := a.peSourceFor(xp); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing explicit PE error = %v", err)
	}

	xp64 := &Image{ID: "xp64", Mode: "winnt32", Arch: "amd64"}
	a2 := newWindowsTestApp(t, xp64, w8)
	if _, err := a2.peSourceFor(xp64); err == nil || !strings.Contains(err.Error(), "Windows 7") {
		t.Fatalf("no 64-bit PE error = %v, want Windows 7 guidance", err)
	}
	if rec := a2.peRecommendedFor(xp64); rec != nil {
		t.Fatalf("unexpected recommendation without a 64-bit PE: %#v", rec)
	}
}

func TestImagesExposePERecommendation(t *testing.T) {
	xp := &Image{ID: "xp", Mode: "winnt32", Arch: "x86", PEImage: "w8"}
	w8 := &Image{ID: "w8", Name: "Windows 8 x86", Mode: "wimboot", Arch: "x86", Wim: []wimFile{{Name: "boot.wim"}}}
	w7 := &Image{ID: "w7", Name: "Windows 7 x86", Mode: "wimboot", Arch: "x86", Wim: []wimFile{{Name: "boot.wim"}}}
	xp64 := &Image{ID: "xp64", Mode: "winnt32", Arch: "amd64"}
	a := newWindowsTestApp(t, xp, w8, w7, xp64)

	rec := httptest.NewRecorder()
	a.hImages(rec, httptest.NewRequest(http.MethodGet, "/api/images", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %q", rec.Code, rec.Body.String())
	}
	var views []struct {
		ID    string `json:"id"`
		PE    string `json:"pe"`
		PERec string `json:"peRec"`
		PEErr string `json:"peErr"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &views); err != nil {
		t.Fatal(err)
	}
	byID := map[string]int{}
	for i, v := range views {
		byID[v.ID] = i
	}
	if v := views[byID["xp"]]; v.PE != w8.ID || v.PERec != w7.ID || v.PEErr != "" {
		t.Fatalf("xp view = %+v, want pe=%s peRec=%s no error", v, w8.ID, w7.ID)
	}
	if v := views[byID["xp64"]]; v.PE != "" || v.PERec != "" || !strings.Contains(v.PEErr, "64-bit Windows PE") {
		t.Fatalf("xp64 view = %+v, want a missing 64-bit PE error", v)
	}
}

func TestWinnt32DriverInjectionAndScript(t *testing.T) {
	dir := t.TempDir()
	setDir := filepath.Join(dir, "drivers", "TestNIC")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"netfoo.inf": "[Version]\nClass=Net\n",
		"netfoo.sys": "driver",
	} {
		if err := os.WriteFile(filepath.Join(setDir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	xp := &Image{
		ID: "xp", Mode: "winnt32", Arch: "x86", Drivers: true,
		Share: `\\server\share`,
	}
	pe := &Image{ID: "w7", Name: "Windows 7 x86", Mode: "wimboot", Arch: "x86", Wim: []wimFile{{Name: "boot.wim", Path: "sources/boot.wim"}}}
	a := &App{
		dir:  dir,
		st:   state{Config: Config{DriversAll: true}, Images: []*Image{xp, pe}},
		subs: map[chan struct{}]bool{},
	}

	bat, _ := a.winpeScripts(xp, "192.168.1.5")
	for _, want := range []string{
		`loading 1 driver folder(s)`,
		`drvload "X:\bootbeam-drivers\d1\netfoo.inf"`,
		`:loaddrivers`,
		`for /r "%SystemRoot%\System32\DriverStore\FileRepository" %%F in (*.inf) do call :loaddriver "%%F"`,
		`if /i "%BB_CLASS%"=="Net" drvload "%BB_INF%" >nul 2>&1`,
		`if /i "%BB_CLASS%"=="SCSIAdapter" drvload "%BB_INF%" >nul 2>&1`,
		`if /i "%BB_CLASS%"=="HDC" drvload "%BB_INF%" >nul 2>&1`,
		`if /i not "%BB_CLASS%"=="System" exit /b 0`,
		`if /i not "%BB_NAME:~0,3%"=="net" exit /b 0`,
		`drvload "%BB_INF%" >nul 2>&1`,
		`winnt32.exe /syspart:C: /tempdrive:C: /makelocalsource /noreboot`,
	} {
		if !strings.Contains(bat, want) {
			t.Fatalf("install.bat missing %q", want)
		}
	}
	for _, bad := range []string{"net1kx64.inf", "netrtl64.inf", "findstr"} {
		if strings.Contains(strings.ToLower(bat), bad) {
			t.Fatalf("install.bat still contains %q", bad)
		}
	}

	rec := httptest.NewRecorder()
	a.hWinPE(rec, httptest.NewRequest(http.MethodGet, "/winpe/xp/install.bat", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `winnt32.exe`) {
		t.Fatalf("GET install.bat: status = %d, body starts %q", rec.Code, rec.Body.String()[:60])
	}

	var boot strings.Builder
	if !a.writeImageBoot(&boot, xp, "http://192.168.1.5:8080") {
		t.Fatal("writeImageBoot rejected winnt32 image")
	}
	bootText := boot.String()
	for _, want := range []string{
		`imgfetch --name netfoo.inf http://192.168.1.5:8080/drivers/TestNIC/netfoo.inf netfoo.inf`,
		`imgfetch --name boot.wim http://192.168.1.5:8080/f/w7/sources/boot.wim boot.wim`,
	} {
		if !strings.Contains(bootText, want) {
			t.Fatalf("boot script missing %q:\n%s", want, bootText)
		}
	}
}

func TestCaptureScriptUsesSharedDriverStoreScan(t *testing.T) {
	im := &Image{ID: "win", Mode: "wimboot", Arch: "x86", Wim: []wimFile{{Name: "boot.wim"}}}
	a := newWindowsTestApp(t, im)
	bat := a.captureScript(im, "192.168.1.5")
	for _, want := range []string{
		`:loaddrivers`,
		`for /r "%SystemRoot%\System32\DriverStore\FileRepository" %%F in (*.inf)`,
		`call :loaddriver "%%F"`,
	} {
		if !strings.Contains(bat, want) {
			t.Fatalf("capture install.bat missing %q", want)
		}
	}
	if strings.Contains(bat, "net1kx64.inf") || strings.Contains(bat, "findstr") {
		t.Fatal("capture install.bat still uses the old hard-coded driver list or findstr")
	}
}

func TestDriverPlanStaysWithinWimbootFileLimit(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "drivers")
	writeSet := func(folder string, files []string) {
		p := filepath.Join(root, "Set", folder)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range files {
			if err := os.WriteFile(filepath.Join(p, name), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	first := []string{"a.inf"}
	for i := 0; i < driverMaxFiles-1; i++ {
		first = append(first, fmt.Sprintf("f%02d.sys", i))
	}
	writeSet("a", first)
	writeSet("b", []string{"b.inf"})

	a := &App{dir: dir, st: state{Config: Config{DriversAll: true}}}
	p := a.buildDriverPlan([]string{"Set"})
	if p.Files != driverMaxFiles || len(p.Groups) != 1 {
		t.Fatalf("plan = %d files in %d groups, want %d in 1 (the second folder must be skipped)", p.Files, len(p.Groups), driverMaxFiles)
	}
	if len(p.Skipped) != 1 || !strings.HasPrefix(p.Skipped[0], "Set/b:") {
		t.Fatalf("Skipped = %v, want Set/b skipped by the file cap", p.Skipped)
	}
}

func TestDriverPlanSkipsNamesWimbootWouldTruncate(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "drivers", "Set", "Long")
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("a", 28) + ".sys" // 32 characters
	for _, name := range []string{"net.inf", long} {
		if err := os.WriteFile(filepath.Join(p, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	a := &App{dir: dir, st: state{Config: Config{DriversAll: true}}}
	plan := a.buildDriverPlan([]string{"Set"})
	if len(plan.Groups) != 0 || plan.Files != 0 {
		t.Fatalf("plan accepted %d files, want none", plan.Files)
	}
	if len(plan.Skipped) != 1 || !strings.Contains(plan.Skipped[0], "longer than Windows PE") {
		t.Fatalf("Skipped = %v, want long-name reason", plan.Skipped)
	}
}

type fakeXPDFile struct {
	name string
	data []byte
}

// fakeXPDMedia is an in-memory I386 tree for testing the XP/2003 driver
// bundle without a real ISO.
type fakeXPDMedia struct {
	files map[string]fakeXPDFile
}

func newFakeXPDMedia() *fakeXPDMedia {
	return &fakeXPDMedia{files: map[string]fakeXPDFile{}}
}

func (m *fakeXPDMedia) add(name string, data []byte) {
	m.files[strings.ToLower(name)] = fakeXPDFile{name: name, data: append([]byte(nil), data...)}
}

func (m *fakeXPDMedia) list() []string {
	out := make([]string, 0, len(m.files))
	for _, f := range m.files {
		out = append(out, f.name)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i]) < strings.ToLower(out[j]) })
	return out
}

func (m *fakeXPDMedia) open(name string) (io.ReaderAt, error) {
	f, ok := m.files[strings.ToLower(name)]
	if !ok {
		return nil, os.ErrNotExist
	}
	return bytes.NewReader(f.data), nil
}

func (m *fakeXPDMedia) read(name string, max int) ([]byte, error) {
	f, ok := m.files[strings.ToLower(name)]
	if !ok {
		return nil, os.ErrNotExist
	}
	if len(f.data) > max {
		return nil, fmt.Errorf("%s is larger than %d bytes", name, max)
	}
	return append([]byte(nil), f.data...), nil
}

func xpdTestCab(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	b, err := buildStoreCab([]cabWriteFile{{Name: name, Data: data}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func xpdTestMultiCab(t *testing.T, files map[string]string) []byte {
	t.Helper()
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	var list []cabWriteFile
	for _, n := range names {
		list = append(list, cabWriteFile{Name: n, Data: []byte(files[n])})
	}
	b, err := buildStoreCab(list)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func xpdTestInf(class, serviceBinary string) []byte {
	return []byte("[Version]\r\nSignature=\"$WINDOWS NT$\"\r\nClass = " + class +
		"\r\n\r\n[AddService]\r\nServiceBinary = " + serviceBinary + "\r\n")
}

func TestParseXPDInfUTF16AndServicePaths(t *testing.T) {
	text := "[Version]\r\nClass=Net\r\n[AddService]\r\n" +
		"ServiceBinary=%12%\\dir\\Foo.SYS\r\n" +
		"ServiceBinary=%12%\\FOO.sys\r\n" +
		"ServiceBinary=%12%\\bar.dll; not a kernel driver\r\n" +
		"ServiceBinary = \"%12%\\baz.sys\" ; comment\r\n"
	data := []byte{0xFF, 0xFE}
	for _, r := range text {
		data = append(data, byte(r), byte(r>>8))
	}
	class, sys := parseXPDInf(data)
	if class != "net" {
		t.Fatalf("class = %q, want net", class)
	}
	if got, want := strings.Join(sys, ","), "baz.sys,foo.sys"; got != want {
		t.Fatalf("sys = %q, want %q", got, want)
	}
}

func TestBuildXPDBundleFrom(t *testing.T) {
	m := newFakeXPDMedia()
	inf := func(name, class, svc string) {
		t.Helper()
		m.add(name, xpdTestCab(t, strings.TrimSuffix(strings.ToUpper(name), ".IN_")+".INF", xpdTestInf(class, svc)))
	}
	netA := xpdTestInf("Net", `%12%\neta.sys`)
	m.add("NETA.IN_", xpdTestCab(t, "NETA.INF", netA))
	inf("NETB.IN_", "Net", `"%12%\sub\NetB.SYS" ; storage`)
	inf("SCSI.IN_", "SCSIAdapter", `%12%\scsi.sys`)
	inf("HDC.IN_", "HDC", `%12%\hdc.sys`)
	inf("NETOLD.IN_", "Net", `%12%\old.sys`)
	inf("NETDRV.IN_", "Net", `%12%\drv.sys`)
	inf("NETLOOSE.IN_", "Net", `%12%\loose.sys`)
	inf("NETDUP.IN_", "Net", `%12%\stale.sys`)
	inf("NETRAW.IN_", "Net", `%12%\raw.sys`)
	inf("MISS.IN_", "Net", `%12%\missing.sys`)
	inf("DISPLAY.IN_", "Display", `%12%\display.sys`)
	inf("NOSVC.IN_", "Net", `%12%\neta.dll`)
	m.add("BAD.IN_", []byte("this is not a cabinet"))
	m.add("LOOSE.INF", xpdTestInf("Net", `%12%\loose2.sys`))
	m.add("NETDUP.INF", xpdTestInf("Net", `%12%\fresh.sys`))
	m.add("SP2.CAB", xpdTestMultiCab(t, map[string]string{"old.sys": "old from sp2"}))
	m.add("SP3.CAB", xpdTestMultiCab(t, map[string]string{
		"old.sys":  "old from sp3",
		"netb.sys": "netb from sp3",
		"neta.sys": "neta from sp3",
		"scsi.sys": "scsi from sp3",
		"hdc.sys":  "hdc from sp3",
	}))
	m.add("DRIVER.CAB", xpdTestMultiCab(t, map[string]string{
		"old.sys":     "old from driver",
		"drv.sys":     "drv from driver",
		"stale.sys":   "stale driver",
		"display.sys": "display driver",
	}))
	m.add("OLD.SY_", xpdTestCab(t, "OLD.SYS", []byte("old from loose")))
	m.add("DRV.SY_", xpdTestCab(t, "DRV.SYS", []byte("drv from loose")))
	m.add("LOOSE.SY_", xpdTestCab(t, "LOOSE.SYS", []byte("loose from sy_")))
	m.add("LOOSE2.SY_", xpdTestCab(t, "LOOSE2.SYS", []byte("loose2 from sy_")))
	m.add("FRESH.SY_", xpdTestCab(t, "FRESH.SYS", []byte("fresh from sy_")))
	m.add("RAW.SYS", []byte("raw loose sys"))

	b, err := buildXPDBundleFrom(m)
	if err != nil {
		t.Fatal(err)
	}
	if b.Files != 20 || b.Infs != 10 || b.Sys != 10 {
		names, _ := cabList(bytes.NewReader(b.Cab))
		t.Fatalf("bundle = %d files, %d INFs, %d SYS, want 20, 10, 10; names=%v skipped=%v", b.Files, b.Infs, b.Sys, names, b.Skipped)
	}
	if len(b.Skipped) != 1 || !strings.Contains(b.Skipped[0], "BAD.IN_") {
		t.Fatalf("Skipped = %v, want BAD.IN_", b.Skipped)
	}
	arc, err := openCab(bytes.NewReader(b.Cab))
	if err != nil {
		t.Fatal(err)
	}
	if len(arc.folders) != 1 || arc.folders[0].compType != 0 {
		t.Fatalf("bundle folders = %+v, want one uncompressed folder", arc.folders)
	}
	names, err := cabList(bytes.NewReader(b.Cab))
	if err != nil {
		t.Fatal(err)
	}
	wantNames := []string{
		"drv.sys", "fresh.sys", "hdc.inf", "hdc.sys", "loose.inf", "loose.sys",
		"loose2.sys", "neta.inf", "neta.sys", "netb.inf", "netb.sys", "netdrv.inf",
		"netdup.inf", "netloose.inf", "netold.inf", "netraw.inf", "old.sys", "raw.sys",
		"scsi.inf", "scsi.sys",
	}
	if got := strings.Join(names, ","); got != strings.Join(wantNames, ",") {
		t.Fatalf("bundle names = %s, want %s", got, strings.Join(wantNames, ","))
	}
	want := map[string]bool{}
	for _, n := range wantNames {
		want[n] = true
	}
	got, err := cabExtract(bytes.NewReader(b.Cab), want)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(wantNames) {
		t.Fatalf("extracted %d files, want %d", len(got), len(wantNames))
	}
	sum := 0
	for _, n := range wantNames {
		e, ok := got[n]
		if !ok {
			t.Fatalf("bundle is missing %s", n)
		}
		sum += len(e.Data)
	}
	if sum != b.Bytes {
		t.Fatalf("Bytes = %d, extracted total = %d", b.Bytes, sum)
	}
	for name, wantText := range map[string]string{
		"old.sys":    "old from sp3",
		"drv.sys":    "drv from driver",
		"netb.sys":   "netb from sp3",
		"loose.sys":  "loose from sy_",
		"loose2.sys": "loose2 from sy_",
		"fresh.sys":  "fresh from sy_",
		"raw.sys":    "raw loose sys",
	} {
		if string(got[name].Data) != wantText {
			t.Fatalf("%s = %q, want %q", name, got[name].Data, wantText)
		}
	}
	if !bytes.Equal(got["neta.inf"].Data, netA) {
		t.Fatal("packed neta.inf content changed in the bundle")
	}
	if !bytes.Contains(got["netdup.inf"].Data, []byte("fresh.sys")) || bytes.Contains(got["netdup.inf"].Data, []byte("stale.sys")) {
		t.Fatalf("loose netdup.inf did not replace the packed one: %q", got["netdup.inf"].Data)
	}
	for _, absent := range []string{"miss.inf", "display.inf", "display.sys", "nosvc.inf", "stale.sys", "missing.sys"} {
		if _, ok := got[absent]; ok {
			t.Fatalf("bundle contains %s, which no selected driver needs", absent)
		}
	}
}

func TestBuildXPDBundleErrors(t *testing.T) {
	if _, err := buildXPDBundleFrom(newFakeXPDMedia()); err == nil || !strings.Contains(err.Error(), "no Windows 2000/XP/2003 Setup directory") {
		t.Fatalf("empty media error = %v, want missing Setup directory", err)
	}
	for arch, want := range map[string]string{"": "i386", "x86": "i386", "amd64": "amd64"} {
		if got := xpdISODir(arch); got != want {
			t.Fatalf("xpdISODir(%q) = %q, want %q", arch, got, want)
		}
	}
	m := newFakeXPDMedia()
	m.add("README.TXT", []byte("nothing here"))
	if _, err := buildXPDBundleFrom(m); err == nil || !strings.Contains(err.Error(), "no Windows 2000/XP/2003") {
		t.Fatalf("no-INF media error = %v", err)
	}
	m.add("NETX.IN_", xpdTestCab(t, "NETX.INF", xpdTestInf("Net", `%12%\nothere.sys`)))
	if _, err := buildXPDBundleFrom(m); err == nil || !strings.Contains(err.Error(), "no usable") {
		t.Fatalf("missing-SYS media error = %v", err)
	}
}

func TestXPDBundleForGuards(t *testing.T) {
	a := newWindowsTestApp(t)
	for _, tc := range []struct {
		name string
		im   *Image
		iso  *isoFS
		want string
	}{
		{"off", &Image{ID: "xp", Mode: "winnt32", Arch: "x86"}, nil, "not enabled"},
		{"arm64", &Image{ID: "xp", Mode: "winnt32", Arch: "arm64", XPDrivers: true}, nil, "not enabled"},
		{"no iso", &Image{ID: "xp", Mode: "winnt32", Arch: "x86", XPDrivers: true}, nil, "ISO"},
	} {
		if _, err := a.xpdBundleFor(tc.im, tc.iso); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: error = %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestCabLZXAndMSZIPFixtures(t *testing.T) {
	const wantSHA = "09c0ee500819f58ea6afe15ab24589ee8d171e323b6d0a1a391dbc3cb114ae0a"
	for _, tc := range []struct {
		file     string
		compType uint16
	}{
		{"testdata/lzx-small.cab", 0x1503},
		{"testdata/mszip-small.cab", 0x0001},
	} {
		t.Run(tc.file, func(t *testing.T) {
			data, err := os.ReadFile(tc.file)
			if err != nil {
				t.Fatal(err)
			}
			arc, err := openCab(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			if len(arc.folders) != 1 || len(arc.files) != 1 {
				t.Fatalf("archive has %d folders and %d files, want 1 and 1", len(arc.folders), len(arc.files))
			}
			if arc.folders[0].compType != tc.compType {
				t.Fatalf("compType = 0x%04x, want 0x%04x", arc.folders[0].compType, tc.compType)
			}
			names, err := cabList(bytes.NewReader(data))
			if err != nil || len(names) != 1 || names[0] != "sample.txt" {
				t.Fatalf("cabList = %v, %v", names, err)
			}
			e, err := cabReadSingle(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			if e.Name != "sample.txt" || len(e.Data) != 37775 {
				t.Fatalf("entry = %q, %d bytes, want sample.txt, 37775 bytes", e.Name, len(e.Data))
			}
			if got := fmt.Sprintf("%x", sha256.Sum256(e.Data)); got != wantSHA {
				t.Fatalf("sha256 = %s, want %s", got, wantSHA)
			}
		})
	}
}

func TestStoreCabRoundTrip(t *testing.T) {
	big := bytes.Repeat([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}, 5000)
	files := []cabWriteFile{
		{Name: "a.inf", Data: []byte("[Version]\r\nClass=Net\r\n")},
		{Name: "big.sys", Data: big},
		{Name: "z.bin", Data: []byte{0xDE, 0xAD, 0xBE, 0xEF}},
	}
	cab, err := buildStoreCab(files)
	if err != nil {
		t.Fatal(err)
	}
	arc, err := openCab(bytes.NewReader(cab))
	if err != nil {
		t.Fatal(err)
	}
	if len(arc.folders) != 1 || arc.folders[0].compType != 0 {
		t.Fatalf("folders = %+v, want one uncompressed folder", arc.folders)
	}
	if got, want := int(arc.folders[0].cData), 3; got != want {
		t.Fatalf("CFDATA blocks = %d, want %d", got, want)
	}
	names, err := cabList(bytes.NewReader(cab))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(names, ","); got != "a.inf,big.sys,z.bin" {
		t.Fatalf("names = %q", got)
	}
	want := map[string]bool{"a.inf": true, "big.sys": true, "z.bin": true}
	got, err := cabExtract(bytes.NewReader(cab), want)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if !bytes.Equal(got[f.Name].Data, f.Data) {
			t.Fatalf("%s differs after round trip (got %d bytes, want %d)", f.Name, len(got[f.Name].Data), len(f.Data))
		}
	}
	// Asking for one early file must not need the rest of the folder.
	one, err := cabExtract(bytes.NewReader(cab), map[string]bool{"a.inf": true})
	if err != nil {
		t.Fatal(err)
	}
	if len(one) != 1 || !bytes.Equal(one["a.inf"].Data, files[0].Data) {
		t.Fatalf("selective extract = %v", one)
	}
	for _, bad := range [][]cabWriteFile{
		nil,
		{{Name: "", Data: []byte("x")}},
		{{Name: "dir/file.sys", Data: []byte("x")}},
	} {
		if _, err := buildStoreCab(bad); err == nil {
			t.Fatalf("buildStoreCab accepted %+v", bad)
		}
	}
}
