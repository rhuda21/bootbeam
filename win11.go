package main

import "strings"

// isWindows11 goes by the name read from the media, so it still works after
// the image was renamed.
func isWindows11(im *Image) bool {
	return im != nil && im.Mode == "wimboot" && strings.HasPrefix(im.detectedName(), "Windows 11")
}

// writeBypassChecks adds the install.bat lines that make Windows 11 Setup skip
// its hardware checks. Setup reads these values from the running Windows PE.
func writeBypassChecks(b *strings.Builder) {
	b.WriteString("echo Bootbeam: skipping the Windows 11 hardware checks.\r\n")
	for _, name := range []string{"TPM", "SecureBoot", "RAM", "CPU", "Storage"} {
		b.WriteString("reg add \"HKLM\\SYSTEM\\Setup\\LabConfig\" /v Bypass" + name + "Check /t REG_DWORD /d 1 /f >nul\r\n")
	}
}
