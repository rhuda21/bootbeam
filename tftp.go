package main

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Tiny read-only TFTP server. Its only job is to hand the iPXE loader to the
// PC's firmware; everything after that goes over HTTP.

func startTFTP(a *App, ifc ifaceInfo) (io.Closer, error) {
	pc, err := listenUnicast(ifc, 69)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(a.dir, "ipxe")
	go func() {
		buf := make([]byte, 1500)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			go tftpHandle(a, dir, ifc, addr, append([]byte(nil), buf[:n]...))
		}
	}()
	return pc, nil
}

func tftpErr(conn net.PacketConn, addr net.Addr, code byte, msg string) {
	pkt := append([]byte{0, 5, 0, code}, msg...)
	pkt = append(pkt, 0)
	conn.WriteTo(pkt, addr)
}

// tftpResolve maps the file name a client asked for to a file under dir. Sub
// folders are allowed (the Secure Boot shim asks for sb/x86_64/ipxe.efi) but a
// request can never leave dir. A request in any other folder falls back to the
// bare file name, as before. Nothing under sb/ ever falls back, so a missing
// signed loader is reported as missing instead of being answered with the
// unsigned one. It returns name "." when the request names no file.
func tftpResolve(dir, req string) (name, full string) {
	r := strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(req, "\\", "/")), "/")
	if r == "" {
		return ".", ""
	}
	if strings.Contains(r, "/") {
		f := filepath.Join(dir, filepath.FromSlash(r))
		if st, err := os.Stat(f); err == nil && st.Mode().IsRegular() {
			return r, f
		}
		if strings.HasPrefix(r, "sb/") {
			return r, f
		}
		r = path.Base(r)
	}
	return r, filepath.Join(dir, filepath.FromSlash(r))
}

func tftpHandle(a *App, dir string, ifc ifaceInfo, addr net.Addr, p []byte) {
	if len(p) < 4 || p[0] != 0 || p[1] != 1 { // read requests only
		return
	}
	parts := bytes.Split(p[2:], []byte{0})
	if len(parts) < 2 {
		return
	}
	name, full := tftpResolve(dir, string(parts[0]))
	host, _, _ := net.SplitHostPort(addr.String())
	opts := map[string]string{}
	for i := 2; i+1 < len(parts); i += 2 {
		opts[strings.ToLower(string(parts[i]))] = string(parts[i+1])
	}
	conn, err := listenUnicast(ifc, 0) // answer from the same address the client asked
	if err != nil {
		log.Printf("TFTP: could not open reply socket for %s: %v", addr, err)
		a.svcError("tftp", host, name, err.Error())
		return
	}
	defer conn.Close()
	if name == "." || name == string(filepath.Separator) {
		a.svcError("tftp", host, name, "file not found")
		tftpErr(conn, addr, 1, "File not found")
		return
	}
	f, err := os.Open(full)
	if err != nil {
		log.Printf("TFTP: file not found: %s (requested by %s)", name, addr)
		a.svcError("tftp", host, name, "file not found")
		a.touch(host, "", "", "Asked for a TFTP file that does not exist: "+name, "")
		tftpErr(conn, addr, 1, "File not found")
		return
	}
	defer f.Close()
	st, _ := f.Stat()
	a.svcBegin("tftp", host, name)
	defer a.svcEnd("tftp")

	blk := 512
	var oack []byte
	if v, ok := opts["blksize"]; ok {
		if n, _ := strconv.Atoi(v); n >= 8 {
			if n > 1468 {
				n = 1468
			}
			blk = n
			oack = append(oack, []byte("blksize\x00"+strconv.Itoa(n)+"\x00")...)
		}
	}
	if _, ok := opts["tsize"]; ok && st != nil {
		oack = append(oack, []byte("tsize\x00"+strconv.FormatInt(st.Size(), 10)+"\x00")...)
	}
	if oack != nil {
		if !tftpSend(conn, addr, append([]byte{0, 6}, oack...), 0) {
			log.Printf("TFTP: OACK not acknowledged by %s for %s", addr, name)
			a.svcError("tftp", host, name, "OACK not acknowledged")
			return
		}
	}
	log.Printf("TFTP: %s downloaded %s", host, name)

	data := make([]byte, 4+blk)
	data[1] = 3
	for block := 1; ; block++ {
		n, err := io.ReadFull(f, data[4:])
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			a.svcError("tftp", host, name, err.Error())
			return
		}
		data[2], data[3] = byte(block>>8), byte(block)
		if !tftpSend(conn, addr, data[:4+n], uint16(block)) {
			log.Printf("TFTP: transfer of %s to %s failed at block %d", name, addr, block)
			a.svcError("tftp", host, name, "transfer failed")
			return
		}
		a.svcBytes("tftp", int64(n))
		if n < blk {
			return
		}
	}
}

// tftpSend sends pkt and waits for the matching ACK, retrying a few times.
func tftpSend(conn net.PacketConn, addr net.Addr, pkt []byte, want uint16) bool {
	ack := make([]byte, 1500)
	for try := 0; try < 5; try++ {
		conn.WriteTo(pkt, addr)
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		for {
			n, from, err := conn.ReadFrom(ack)
			if err != nil {
				break // timeout: resend
			}
			if from.String() != addr.String() || n < 4 {
				continue
			}
			if ack[1] == 4 && uint16(ack[2])<<8|uint16(ack[3]) == want {
				return true
			}
			if ack[1] == 5 {
				return false
			}
		}
	}
	return false
}

// ---------- iPXE loader files ----------
// Normally built into Bootbeam (see assets/ipxe); otherwise downloaded once
// from the official iPXE project. Each file lists several
// candidate URLs; the first one that returns a plausible binary wins. If you are
// offline, copy these files into <data>/ipxe/ yourself.
//
// ipxe.efi / snponly-arm64.efi / undionly.kpxe go out over TFTP to the PC's
// firmware. wimboot is fetched by iPXE over HTTP (used for Windows images).

var ipxeFiles = map[string][]string{
	"undionly.kpxe": {
		"https://boot.ipxe.org/x86_64-pcbios/ipxe.pxe",
		"https://boot.ipxe.org/x86_64-pcbios/undionly.kpxe",
		"https://boot.ipxe.org/undionly.kpxe",
	},
	"ipxe.efi": {
		"https://boot.ipxe.org/x86_64-efi/snponly.efi",
		"https://boot.ipxe.org/x86_64-efi/ipxe.efi",
	},
	"snponly-arm64.efi": {
		"https://boot.ipxe.org/arm64-efi/snponly.efi",
		"https://boot.ipxe.org/arm64-efi/ipxe.efi",
	},
	"wimboot": {"https://github.com/ipxe/wimboot/releases/latest/download/wimboot"},
}

// ipxeFS is where bundled loaders are read from; tests replace it.
var ipxeFS fs.FS = ipxeAssets

// bundledLoader returns the copy of a loader embedded at build time, or nil
// when this build does not carry it (or only a placeholder).
func bundledLoader(name string) []byte {
	b, err := fs.ReadFile(ipxeFS, "assets/ipxe/"+name)
	if err != nil || len(b) < 4096 {
		return nil
	}
	return b
}

func writeFileAtomic(dst string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(dst+".part", data, 0o644); err != nil {
		return err
	}
	return os.Rename(dst+".part", dst)
}

func (a *App) setIPXE(name, s string) {
	a.mu.Lock()
	a.ipxe[name] = s
	a.mu.Unlock()
	a.notify()
}

func (a *App) ensureIPXE() {
	a.mu.Lock()
	if a.ipxeBusy {
		a.mu.Unlock()
		return
	}
	a.ipxeBusy = true
	a.mu.Unlock()
	// The signed Secure Boot loaders are installed last; they are only
	// downloaded when the setting is on.
	defer a.ensureSecureBoot(a.secureBootOn())
	defer func() {
		a.mu.Lock()
		a.ipxeBusy = false
		a.mu.Unlock()
	}()
	for name, urls := range ipxeFiles {
		dst := filepath.Join(a.dir, "ipxe", name)
		if _, err := os.Stat(dst); err == nil {
			a.setIPXE(name, "ready")
			continue
		}
		// Prefer the copy built into Bootbeam; download only when this build
		// does not carry one.
		if b := bundledLoader(name); b != nil {
			if err := writeFileAtomic(dst, b); err == nil {
				log.Printf("%s: installed the copy built into Bootbeam", name)
				a.setIPXE(name, "ready")
				continue
			} else {
				log.Printf("%s: could not write the built-in copy: %v", name, err)
			}
		}
		a.setIPXE(name, "downloading")
		var lastErr error
		for _, u := range urls {
			if lastErr = download(u, dst); lastErr == nil {
				break
			}
			log.Printf("%s: %s failed: %v", name, u, lastErr)
		}
		if lastErr != nil {
			log.Printf("could not download %s (copy it into %s by hand)", name, filepath.Dir(dst))
			a.setIPXE(name, "missing")
			continue
		}
		a.setIPXE(name, "ready")
	}
}

// download fetches url to dst, refusing anything that is clearly not a binary
// (an HTML error page, an empty body).
func download(url, dst string) error {
	c := &http.Client{Timeout: 2 * time.Minute}
	resp, err := c.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("HTTP %s", resp.Status)
	}
	f, err := os.Create(dst + ".part")
	if err != nil {
		return err
	}
	n, err := io.Copy(f, resp.Body)
	f.Close()
	if err == nil && n < 4096 {
		err = fmt.Errorf("only %d bytes received", n)
	}
	if err == nil {
		head := make([]byte, 16)
		if g, e := os.Open(dst + ".part"); e == nil {
			g.Read(head)
			g.Close()
		}
		if bytes.HasPrefix(bytes.ToLower(bytes.TrimSpace(head)), []byte("<")) {
			err = fmt.Errorf("got a web page instead of a binary")
		}
	}
	if err != nil {
		os.Remove(dst + ".part")
		return err
	}
	return os.Rename(dst+".part", dst)
}
