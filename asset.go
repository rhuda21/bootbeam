package main

import (
	"embed"
	_ "embed"
	"net/http"
)

// agentEXE64 and agentEXE32 are the WinPE helper, built from agent/ before
// bootbeam itself. Keeping them embedded means users still get one finished
// program; wimboot injects the matching one into X:\Windows\System32 when a
// Windows image boots.
//
// They are built with Go 1.10.8, the last release that runs on Windows Vista /
// XP based Windows PE. A newer Go toolchain produces a helper that old Windows
// PE refuses to start, so build.sh pins the agent toolchain and must not be
// "upgraded".
//
//go:embed assets/winpeagent-amd64.exe
var agentEXE64 []byte

//go:embed assets/winpeagent-386.exe
var agentEXE32 []byte

// linuxAgent64 and linuxAgentARM64 are the helper for Linux live systems, built
// from agent/linux/ (pure Go, no cgo). The initrd hook downloads the matching
// one from /linuxagent and installs it in the live system's writable overlay.
//
//go:embed assets/linuxagent-amd64
var linuxAgent64 []byte

//go:embed assets/linuxagent-arm64
var linuxAgentARM64 []byte

// memdiskImage is Syslinux's BIOS loader. Windows 2000/XP/2003 Setup media
// boot from a no-emulation El Torito catalog, which iPXE's sanboot cannot
// attach ("El Torito requires emulation type 02"). iPXE downloads this and the
// ISO over HTTP; memdisk then emulates the CD-ROM from RAM.
//
//go:embed assets/memdisk
var memdiskImage []byte

// ipxeAssets holds the iPXE loaders and wimboot that build.sh fetched into
// assets/ipxe (scripts/fetch-ipxe.sh). ensureIPXE copies any that are missing
// into the data folder, so no download is needed at run time. A build without
// them still works: those files are downloaded on first start instead.
//
//go:embed assets/ipxe
var ipxeAssets embed.FS

// menuBackground is the picture behind the boot menu. It is
// 800x600 (a mode every BIOS and UEFI machine offers), with the logo at the top and the middle left clear for the menu.
//
//go:embed assets/menu-bg.png
var menuBackground []byte

func (a *App) hMenuBackground(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "max-age=3600")
	w.Write(menuBackground)
}
