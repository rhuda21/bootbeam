package main

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// portalScreenshot asks the xdg-desktop-portal Screenshot interface for a
// non-interactive workspace picture. KDE's portal implements this without a
// dialog by capturing the workspace through KWin and returning a file URI.
func portalScreenshot(d *dbusConn, maxW, quality int) ([]byte, int, int, error) {
	if d == nil {
		return nil, 0, 0, fmt.Errorf("no desktop session bus")
	}
	// Queueing signals arrives by path after the call returns; old Response
	// signals from earlier screenshots are no longer interesting.
	d.pruneSignals("org.freedesktop.portal.Request", "Response")
	if err := d.addMatch("type='signal',interface='org.freedesktop.portal.Request',member='Response'"); err != nil {
		return nil, 0, 0, err
	}
	token := "bootbeam" + strconv.FormatInt(time.Now().UnixNano(), 10)
	rep, err := d.dbusCall("org.freedesktop.portal.Desktop", "/org/freedesktop/portal/desktop",
		"org.freedesktop.portal.Screenshot", "Screenshot", "sa{sv}", func(w *dbusWriter) {
			w.str("")
			writeASV(w, map[string]any{
				"handle_token": token,
				"interactive":  false,
			})
		}, nil)
	if err != nil {
		return nil, 0, 0, err
	}
	r := dbusReader{b: rep.body}
	handle, err := r.str()
	if err != nil || handle == "" {
		return nil, 0, 0, fmt.Errorf("portal returned no request handle")
	}
	sig, err := d.waitSignal(handle, "org.freedesktop.portal.Request", "Response", 10*time.Second)
	if err != nil {
		return nil, 0, 0, err
	}
	body := dbusReader{b: sig.body}
	response, err := body.u32()
	if err != nil {
		return nil, 0, 0, err
	}
	results, err := body.asv()
	if err != nil {
		return nil, 0, 0, err
	}
	if response != 0 {
		if response == 1 {
			return nil, 0, 0, fmt.Errorf("screenshot request was cancelled")
		}
		return nil, 0, 0, fmt.Errorf("screenshot request failed (portal response %d)", response)
	}
	uri, _ := results["uri"].(string)
	path, err := portalFile(uri)
	if err != nil {
		return nil, 0, 0, err
	}
	defer os.Remove(path)
	png, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("read portal screenshot: %w", err)
	}
	return pngToJPEG(png, maxW, quality)
}

func portalFile(uri string) (string, error) {
	if uri == "" {
		return "", fmt.Errorf("portal returned no screenshot file")
	}
	u, err := url.Parse(uri)
	if err != nil {
		return "", fmt.Errorf("bad screenshot URI %q", uri)
	}
	if u.Scheme != "file" {
		return "", fmt.Errorf("screenshot URI is not a local file: %q", uri)
	}
	if u.Host != "" && u.Host != "localhost" {
		return "", fmt.Errorf("screenshot URI is on another host: %q", uri)
	}
	p := u.Path
	if p == "" {
		return "", fmt.Errorf("portal returned no screenshot path")
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("screenshot path is not absolute: %q", p)
	}
	p = filepath.Clean(p)
	if p == string(filepath.Separator) {
		return "", fmt.Errorf("portal returned an unusable screenshot path")
	}
	return p, nil
}
