package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBypassWindows11Checks(t *testing.T) {
	w11 := &Image{ID: "w11", Name: "My PC", AutoName: "Windows 11 x64 Version 24H2", Mode: "wimboot", Share: `\\srv\w11`}
	w10 := &Image{ID: "w10", Name: "Windows 10 x64", Mode: "wimboot", Share: `\\srv\w10`}
	a := newWindowsTestApp(t, w11, w10)
	patch := func(id, body string) int {
		rec := httptest.NewRecorder()
		a.hImage(rec, httptest.NewRequest(http.MethodPatch, "/api/images/"+id, strings.NewReader(body)))
		return rec.Code
	}
	script := func(im *Image) string { s, _ := a.winpeScripts(im, "10.0.0.1"); return s }

	if strings.Contains(script(w11), "LabConfig") {
		t.Fatal("the checks are skipped without being asked")
	}
	if c := patch("w11", `{"bypassChecks":true}`); c != http.StatusOK || !w11.BypassChecks {
		t.Fatalf("turning it on: %d", c)
	}
	s := script(w11)
	for _, v := range []string{"TPM", "SecureBoot", "RAM", "CPU", "Storage"} {
		i := strings.Index(s, `reg add "HKLM\SYSTEM\Setup\LabConfig" /v Bypass`+v+"Check /t REG_DWORD /d 1 /f")
		if i < 0 || i > strings.Index(s, `"%SETUP%"`+"\r\n") || i > strings.Index(s, "/unattend:") {
			t.Fatalf("%s check is not skipped before Setup starts", v)
		}
	}
	if c := patch("w10", `{"bypassChecks":true}`); c != http.StatusBadRequest || w10.BypassChecks {
		t.Fatalf("Windows 10: %d", c)
	}
	if c := patch("w11", `{"bypassChecks":false}`); c != http.StatusOK || strings.Contains(script(w11), "LabConfig") {
		t.Fatalf("turning it off: %d", c)
	}
}
