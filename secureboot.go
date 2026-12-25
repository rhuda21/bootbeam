package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"time"
)

// UEFI Secure Boot support.
//
// A PC with Secure Boot on refuses the normal ipxe.efi. The iPXE project
// publishes a Microsoft-signed shim plus matching iPXE binaries
// (https://ipxe.org/secboot). With the setting on, 64-bit UEFI computers are
// sent "<dir>/ipxe-shim.efi" instead of "ipxe.efi". The shim then loads
// "ipxe.efi" from the same TFTP folder, so the two files must sit together.
//
// Layout under pxe-data/ipxe (and under assets/ipxe in the build):
//
//	sb/x86_64/ipxe-shim.efi   the signed shim (iPXE ships it as shimx64.efi)
//	sb/x86_64/ipxe.efi        the signed iPXE the shim loads (the bundle's snponly.efi)
//	sb/arm64/...              the same for 64-bit ARM
//
// The files come from the build (scripts/fetch-ipxe.sh embeds them). A build
// without them downloads the bundle once when the setting is turned on.

// sbBundleURL is the signed bundle published with every iPXE release.
var sbBundleURL = "https://github.com/ipxe/ipxe/releases/latest/download/ipxeboot.tar.gz"

// sbArchs maps a UEFI client architecture (DHCP option 93) to our folder, and
// the folder to the names inside the iPXE bundle.
var sbDirs = []struct {
	dir     string // under ipxe/
	bundle  string // folder inside ipxeboot.tar.gz
	shimSrc string // the shim's name there
}{
	{"sb/x86_64", "ipxeboot/x86_64-sb/", "shimx64.efi"},
	{"sb/arm64", "ipxeboot/arm64-sb/", "shimaa64.efi"},
}

const (
	sbShim = "ipxe-shim.efi"
	sbIPXE = "ipxe.efi"
)

func sbDirFor(arch int) string {
	switch arch {
	case 7, 9: // x64 UEFI
		return "sb/x86_64"
	case 11: // ARM64 UEFI
		return "sb/arm64"
	}
	return ""
}

func (a *App) secureBootOn() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.st.Config.SecureBoot
}

// sbFilesPresent reports whether the shim and its iPXE are both in place. It
// does not take a.mu, so it is safe to call with the lock held.
func (a *App) sbFilesPresent(dir string) bool {
	for _, n := range []string{sbShim, sbIPXE} {
		st, err := os.Stat(filepath.Join(a.dir, "ipxe", filepath.FromSlash(dir), n))
		if err != nil || !st.Mode().IsRegular() || st.Size() < 4096 {
			return false
		}
	}
	return true
}

// sbLoader is the boot file to offer a UEFI client of this architecture, or ""
// to keep the normal loader (setting off, other architecture, or files missing).
func (a *App) sbLoader(arch int) string {
	dir := sbDirFor(arch)
	if dir == "" || !a.secureBootOn() || !a.sbFilesPresent(dir) {
		return ""
	}
	return dir + "/" + sbShim
}

// sbState is "ready" when the files for x64 are in place, otherwise whatever
// the last attempt left behind ("downloading", "missing").
func (a *App) sbStateLocked() string {
	if a.sbFilesPresent("sb/x86_64") {
		return "ready"
	}
	if a.sbBusy {
		return "downloading"
	}
	return "missing"
}

// secureBootOK says whether an image can boot on a computer that has Secure
// Boot turned on. Windows (wimboot is Microsoft-signed) and whole-ISO disc
// boots (the firmware checks the disc's own loader) can; Linux kernels loaded
// by iPXE and memdisk cannot.
func secureBootOK(im *Image) (bool, string) {
	if im == nil {
		return false, "not available with Secure Boot"
	}
	switch im.Mode {
	case "wimboot", "winnt32":
		return true, ""
	case "sanboot":
		if im.LoadRAM {
			return false, "BIOS only, not available with Secure Boot"
		}
		return true, ""
	case "memdisk":
		return false, "BIOS only, not available with Secure Boot"
	}
	return false, "not available with Secure Boot"
}

// ensureSecureBoot puts the signed loaders into the data folder: first from
// the copy built into Bootbeam, then (only when download is true) from the
// iPXE project. Files that are already there are never replaced.
func (a *App) ensureSecureBoot(download bool) {
	missing := func() []string {
		var m []string
		for _, d := range sbDirs {
			if !a.sbFilesPresent(d.dir) {
				m = append(m, d.dir)
			}
		}
		return m
	}
	root := filepath.Join(a.dir, "ipxe")
	for _, d := range missing() {
		for _, n := range []string{sbShim, sbIPXE} {
			dst := filepath.Join(root, filepath.FromSlash(d), n)
			if st, err := os.Stat(dst); err == nil && st.Size() >= 4096 {
				continue
			}
			if b := bundledLoader(d + "/" + n); b != nil {
				if err := writeFileAtomic(dst, b); err != nil {
					log.Printf("Secure Boot: could not write %s: %v", dst, err)
				}
			}
		}
	}
	m := missing()
	if len(m) == 0 || !download {
		return
	}
	a.mu.Lock()
	if a.sbBusy {
		a.mu.Unlock()
		return
	}
	a.sbBusy = true
	a.mu.Unlock()
	a.notify()
	err := a.downloadSBBundle()
	a.mu.Lock()
	a.sbBusy = false
	a.mu.Unlock()
	if err != nil {
		log.Printf("Secure Boot: could not get the signed loaders: %v (run scripts/fetch-ipxe.sh and rebuild, or copy ipxeboot/x86_64-sb and arm64-sb into %s by hand)", err, root)
	} else {
		log.Printf("Secure Boot: signed loaders downloaded")
	}
	a.notify()
}

// downloadSBBundle fetches ipxeboot.tar.gz and extracts just the files we need.
// The archive also holds symbolic links under the same names, which are
// skipped: only regular files are written, under our own names.
func (a *App) downloadSBBundle() error {
	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Get(sbBundleURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %s", sbBundleURL, resp.Status)
	}
	gz, err := gzip.NewReader(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	want := map[string]string{} // archive name -> destination under ipxe/
	for _, d := range sbDirs {
		want[d.bundle+d.shimSrc] = d.dir + "/" + sbShim
		want[d.bundle+"snponly.efi"] = d.dir + "/" + sbIPXE // uses the firmware's network driver; the full build crashes some VMware firmware
	}
	got := 0
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		dst, ok := want[path.Clean(h.Name)]
		if !ok || h.Typeflag != tar.TypeReg {
			continue
		}
		b, err := io.ReadAll(io.LimitReader(tr, 8<<20))
		if err != nil {
			return err
		}
		if len(b) < 4096 || !bytes.HasPrefix(b, []byte("MZ")) {
			return fmt.Errorf("%s is not an EFI program", h.Name)
		}
		if err := writeFileAtomic(filepath.Join(a.dir, "ipxe", filepath.FromSlash(dst)), b); err != nil {
			return err
		}
		got++
	}
	if got != len(want) {
		return fmt.Errorf("the bundle held %d of the %d files expected", got, len(want))
	}
	return nil
}

// hSecureBoot reads or changes the Secure Boot setting.
func (a *App) hSecureBoot(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var req struct {
			On *bool `json:"on"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if req.On == nil {
			http.Error(w, "send {\"on\": true} or {\"on\": false}", http.StatusBadRequest)
			return
		}
		a.mu.Lock()
		a.st.Config.SecureBoot = *req.On
		a.saveLocked()
		a.mu.Unlock()
		if *req.On {
			go a.ensureSecureBoot(true)
		}
		a.notify()
	}
	a.mu.Lock()
	resp := map[string]any{"on": a.st.Config.SecureBoot, "state": a.sbStateLocked()}
	a.mu.Unlock()
	writeJSON(w, resp)
}
