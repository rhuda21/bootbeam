package main

import (
	"compress/gzip"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

//go:embed web
var webFS embed.FS

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	sub, _ := fs.Sub(webFS, "web")
	mux.Handle("/", http.FileServer(http.FS(sub)))

	// Used by PXE clients (open on the network).
	mux.HandleFunc("/boot.ipxe", a.hBoot)
	mux.HandleFunc("/menu.ipxe", a.hMenu)
	mux.HandleFunc("/nic.ipxe", a.hNIC)
	mux.HandleFunc("/iso/", a.hISO)
	mux.HandleFunc("/f/", a.hFile)
	mux.HandleFunc("/pve/", a.hPVEInitrd)
	mux.HandleFunc("/wimboot", a.hWimboot)
	mux.HandleFunc("/memdisk", a.hMemdisk)
	mux.HandleFunc("/menu-bg.png", a.hMenuBackground)
	mux.HandleFunc("/agent.exe", a.hAgentEXE)
	mux.HandleFunc("/linuxagent", a.hLinuxAgent)
	mux.HandleFunc("/agent/", a.hAgent)
	mux.HandleFunc("/winpe/", a.hWinPE)
	mux.HandleFunc("/hook/", a.hHook)
	mux.HandleFunc("/drivers/", a.hDriverFile)
	mux.HandleFunc("/auto/", a.hAuto)

	// Used by the web UI (this computer, or anyone holding the access token).
	mux.HandleFunc("/api/status", a.guard(a.hStatus))
	mux.HandleFunc("/api/boot", a.guard(a.hBootTarget))
	mux.HandleFunc("/api/server", a.guard(a.hServer))
	mux.HandleFunc("/api/quit", a.guard(a.hQuit))
	mux.HandleFunc("/api/reset", a.guard(a.hReset))
	mux.HandleFunc("/api/disk-assignment", a.guard(a.hDiskAssignment))
	mux.HandleFunc("/api/config", a.guard(a.hConfig))
	mux.HandleFunc("/api/dhcp", a.guard(a.hDHCP))
	mux.HandleFunc("/api/images", a.guard(a.hImages))
	mux.HandleFunc("/api/images/order", a.guard(a.hImageOrder))
	mux.HandleFunc("/api/images/", a.guard(a.hImage))
	mux.HandleFunc("/api/disks", a.guard(a.hDisks))
	mux.HandleFunc("/api/disks/", a.guard(a.hDisk))
	mux.HandleFunc("/api/upload", a.guard(a.hUpload))
	mux.HandleFunc("/api/clients", a.guard(a.hClients))
	mux.HandleFunc("/api/clients/", a.guard(a.hClientAction))
	mux.HandleFunc("/api/events", a.guard(a.hEvents))
	mux.HandleFunc("/api/ipxe/retry", a.guard(a.hRetry))
	mux.HandleFunc("/api/smbport", a.guard(a.hSMBPort))
	mux.HandleFunc("/api/winsmb", a.guard(a.hWinSMB))
	mux.HandleFunc("/api/drivers", a.guard(a.hDrivers))
	mux.HandleFunc("/api/secureboot", a.guard(a.hSecureBoot))
	mux.HandleFunc("/api/update", a.guard(a.hUpdate))
	mux.HandleFunc("/api/update/check", a.guard(a.hUpdateCheck))
	return a.countHTTP(mux)
}

// countHTTP feeds the HTTP row on the dashboard. Only the routes a booting
// computer uses are counted: counting the dashboard's own status polls would
// drown out the boot traffic, and the /api/ routes are not part of the boot
// service. Bytes are added as the response is written, so an ISO download shows
// up while it is still going.
func (a *App) countHTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if !bootHTTPPath(p) {
			next.ServeHTTP(w, r)
			return
		}
		ip, _, _ := net.SplitHostPort(r.RemoteAddr)
		file := bootHTTPFile(p)
		a.svcBegin("http", ip, file)
		cw := &httpCountWriter{ResponseWriter: w, a: a, status: http.StatusOK}
		defer func() {
			if cw.status >= 400 {
				a.svcError("http", ip, file, fmt.Sprintf("HTTP %d", cw.status))
			}
			a.svcEnd("http")
		}()
		next.ServeHTTP(cw, r)
	})
}

type httpCountWriter struct {
	http.ResponseWriter
	a      *App
	status int
}

func (w *httpCountWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *httpCountWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	if n > 0 {
		w.a.svcBytes("http", int64(n))
	}
	return n, err
}

func bootHTTPPath(p string) bool {
	switch p {
	case "/boot.ipxe", "/menu.ipxe", "/nic.ipxe", "/menu-bg.png", "/wimboot", "/memdisk", "/agent.exe", "/linuxagent":
		return true
	}
	for _, prefix := range []string{"/iso/", "/f/", "/pve/", "/winpe/", "/hook/", "/drivers/", "/auto/"} {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

// bootHTTPFile names the file shown in the HTTP row: the ISO name, the file
// taken out of it, or the generated script.
func bootHTTPFile(p string) string {
	if rest := strings.TrimPrefix(p, "/iso/"); rest != p {
		return rest
	}
	if rest := strings.TrimPrefix(p, "/f/"); rest != p {
		if i := strings.IndexByte(rest, '/'); i >= 0 && i+1 < len(rest) {
			return rest[i+1:]
		}
		return rest
	}
	return path.Base(p)
}

func (a *App) guard(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			if o := r.Header.Get("Origin"); o != "" {
				if u, err := url.Parse(o); err != nil || u.Host != r.Host {
					http.Error(w, "cross-site request blocked", http.StatusForbidden)
					return
				}
			}
		}
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		tok := r.URL.Query().Get("token")
		if tok == "" {
			tok = r.Header.Get("X-Token")
		}
		a.mu.Lock()
		want := a.st.Config.Token
		a.mu.Unlock()
		if isLocalHost(host) || (tok != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(want)) == 1) {
			h(w, r)
			return
		}
		http.Error(w, "Not allowed. Open the link printed in the Bootbeam window (it includes an access token).", http.StatusUnauthorized)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// ---------- UI API ----------

func (a *App) hStatus(w http.ResponseWriter, r *http.Request) {
	sel := a.selectedIfaces()
	ifc, _ := a.selectedIP()
	iscsiTargets := make([]map[string]any, 0)
	for _, target := range a.iscsiTargets() {
		kind := target.kind
		iscsiTargets = append(iscsiTargets, map[string]any{"iqn": target.name, "id": target.id, "image": target.image, "size": target.size, "kind": kind})
	}
	a.mu.Lock()
	files := map[string]string{}
	for n := range ipxeFiles {
		s := a.ipxe[n]
		if s == "" {
			s = "checking"
		}
		files[n] = s
	}
	resp := map[string]any{
		"running":         a.running,
		"error":           a.lastErr,
		"ip":              ifc.IP,
		"dhcpMode":        a.st.Config.DHCPMode,
		"httpPort":        a.httpPort,
		"ipxe":            files,
		"smb":             a.smbActive,
		"nfs":             a.nfsActive,
		"iscsi":           a.iscsiActive,
		"nextBoot":        a.st.NextBoot,
		"remember":        a.st.Remember,
		"winSMB":          a.st.Config.WinSMB,
		"secureBoot":      a.st.Config.SecureBoot,
		"secureBootState": a.sbStateLocked(),
	}
	disks := make([]Disk, 0, len(a.st.Disks))
	for _, d := range a.st.Disks {
		if d != nil {
			disks = append(disks, *d)
		}
	}
	if a.st.Config.WinSMB {
		resp["winSMBUser"] = a.st.Config.WinSMBUser
	}
	smbActive := a.smbActive
	smbPortBusy := a.smbPortBusy
	serverStopped := a.st.Config.ServerStopped
	winSMB := a.st.Config.WinSMB
	iscsiAddr := a.iscsiAddr
	a.mu.Unlock()
	_, iscsiPort, _ := net.SplitHostPort(iscsiAddr)
	resp["iscsiPort"] = iscsiPort
	resp["region"] = currentRegion()
	resp["iscsiTargets"] = iscsiTargets
	resp["disks"] = a.diskViews(disks)
	if runtime.GOOS == "windows" {
		resp["windows"] = true
		resp["elevated"] = isElevated()
		resp["serverStopped"] = serverStopped
		// Offer the "free port 445" action only when the built-in share failed
		// to bind the standard SMB port and Windows sharing is not the mode in
		// use (there, port 445 belongs to Windows on purpose).
		if !smbActive && smbPortBusy && !winSMB {
			if _, port, err := net.SplitHostPort(a.smbAddr); err == nil && port == "445" {
				resp["port445"] = "taken"
			}
		}
	}
	chosen := map[string]bool{}
	var ips []string
	for _, i := range sel {
		chosen[i.IP] = true
		ips = append(ips, i.IP)
	}
	all := localIfaces()
	for k := range all {
		all[k].Selected = chosen[all[k].IP]
	}
	resp["ifaces"] = all
	resp["ips"] = ips
	// Per-service live state and counters. The old booleans above stay for
	// clients that have not been reloaded yet.
	resp["services"] = a.serviceViews()
	resp["dhcp"] = a.dhcpView()
	writeJSON(w, resp)
}

func (a *App) hServer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Action string `json:"action"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	resp := map[string]string{}
	switch req.Action {
	case "start":
		if err := a.startNetboot(); err != nil {
			resp["error"] = err.Error()
		} else {
			a.setAutoStart(true)
		}
	case "stop":
		a.stopNetboot()
		a.setAutoStart(false)
	default:
		http.Error(w, "bad action", http.StatusBadRequest)
		return
	}
	writeJSON(w, resp)
}

func (a *App) hQuit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, map[string]string{"status": "shutting down"})
	a.signalShutdown()
}

// hBootTarget remembers what a computer should start on its next PXE boot.
// With a "mac" it applies to that computer; without one, to whichever computer
// asks for the boot menu next. An empty image goes back to the normal menu.
func (a *App) hBootTarget(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		MAC      string `json:"mac"`
		Image    string `json:"image"`
		Remember bool   `json:"remember"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	req.Image = strings.TrimSpace(req.Image)
	a.mu.Lock()
	// "capture:<image id>" starts that Windows installer's Windows PE in
	// capture mode, once, for one computer.
	if strings.HasPrefix(req.Image, bootCapturePrefix) {
		id := strings.TrimPrefix(req.Image, bootCapturePrefix)
		ok := false
		for _, im := range a.st.Images {
			if im.ID == id && im.Mode == "wimboot" && bootableImage(im) {
				ok = true
			}
		}
		if !ok || req.Remember || strings.TrimSpace(req.MAC) == "" {
			a.mu.Unlock()
			http.Error(w, "capture mode needs one computer and a Windows installer image (it is used once)", http.StatusBadRequest)
			return
		}
	} else if req.Image != "" {
		found := false
		for _, im := range a.st.Images {
			if im.ID == req.Image && bootableImage(im) {
				found = true
				break
			}
		}
		for _, disk := range a.st.Disks {
			if disk != nil && disk.ID == req.Image && disk.Attached {
				found = true
				break
			}
		}
		if !found {
			a.mu.Unlock()
			http.Error(w, "that image or disk cannot be booted over the network", http.StatusBadRequest)
			return
		}
	}
	mac := strings.ToLower(strings.TrimSpace(req.MAC))
	if normalized, ok := normalizeClientMAC(mac); ok {
		mac = normalized
	}
	if mac != "" && req.Remember {
		if a.st.Remember == nil {
			a.st.Remember = map[string]string{}
		}
		// Remembering "the normal menu" means the assignment goes away.
		if req.Image == "" {
			delete(a.st.Remember, mac)
			if a.st.BootOne == nil {
				a.st.BootOne = map[string]string{}
			}
			a.st.BootOne[mac] = bootMenuOnce
		} else {
			a.st.Remember[mac] = req.Image
			delete(a.st.BootOne, mac)
		}
	} else if mac != "" {
		if a.st.BootOne == nil {
			a.st.BootOne = map[string]string{}
		}
		if req.Image == "" {
			a.st.BootOne[mac] = bootMenuOnce
		} else {
			a.st.BootOne[mac] = req.Image
		}
	} else {
		a.st.NextBoot = req.Image
	}
	a.saveLocked()
	a.mu.Unlock()
	a.notify()
	writeJSON(w, map[string]string{})
}

const bootMenuOnce = "@menu"

// bootCapturePrefix marks a one-time capture-mode choice in the boot choices.
const bootCapturePrefix = "capture:"

func normalizeClientMAC(value string) (string, bool) {
	mac, err := net.ParseMAC(strings.TrimSpace(value))
	if err != nil || len(mac) != 6 {
		return "", false
	}
	return strings.ToLower(mac.String()), true
}

func (a *App) hDiskAssignment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		MAC    string `json:"mac"`
		DiskID string `json:"diskId"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	mac, ok := normalizeClientMAC(req.MAC)
	if !ok {
		http.Error(w, "a valid computer MAC address is required", http.StatusBadRequest)
		return
	}
	diskID := strings.TrimSpace(req.DiskID)
	a.mu.Lock()
	if diskID != "" {
		if a.iscsiAddr == "off" {
			a.mu.Unlock()
			http.Error(w, "iSCSI is disabled; restart Bootbeam with iSCSI enabled before assigning a disk", http.StatusConflict)
			return
		}
		attached := false
		for _, disk := range a.st.Disks {
			if disk != nil && disk.ID == diskID && disk.Attached {
				attached = true
				break
			}
		}
		if !attached {
			a.mu.Unlock()
			http.Error(w, "choose an attached iSCSI disk", http.StatusBadRequest)
			return
		}
		if a.st.DiskAssignments == nil {
			a.st.DiskAssignments = map[string]string{}
		}
		a.st.DiskAssignments[mac] = diskID
	} else {
		delete(a.st.DiskAssignments, mac)
	}
	a.saveLocked()
	a.mu.Unlock()
	a.notify()
	writeJSON(w, map[string]string{})
}

func (a *App) hConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IP       string   `json:"ip"`       // old clients: a single connection
		IPs      []string `json:"ips"`      // tick several connections
		DHCPMode string   `json:"dhcpMode"` // proxy (default) or server
	}
	json.NewDecoder(r.Body).Decode(&req)
	if req.IP != "" && len(req.IPs) == 0 {
		req.IPs = []string{req.IP}
	}
	valid := map[string]bool{}
	for _, i := range localIfaces() {
		valid[i.IP] = true
	}
	var ips []string
	for _, ip := range req.IPs {
		if valid[ip] {
			ips = append(ips, ip)
		}
	}
	if len(ips) == 0 {
		http.Error(w, "pick at least one network connection", http.StatusBadRequest)
		return
	}
	a.mu.Lock()
	if req.DHCPMode != "" && req.DHCPMode != dhcpModeProxy && req.DHCPMode != dhcpModeServer {
		a.mu.Unlock()
		http.Error(w, "DHCP mode must be proxy or server", http.StatusBadRequest)
		return
	}
	a.st.Config.IPs = ips
	if req.DHCPMode != "" {
		a.st.Config.DHCPMode = req.DHCPMode
	}
	a.saveLocked()
	was := a.running
	a.mu.Unlock()
	resp := map[string]string{}
	if was {
		a.stopNetboot()
		if err := a.startNetboot(); err != nil {
			resp["error"] = err.Error()
		}
	}
	a.notify()
	writeJSON(w, resp)
}

func (a *App) hRetry(w http.ResponseWriter, r *http.Request) {
	go a.ensureIPXE()
	writeJSON(w, map[string]string{})
}

// hSMBPort frees TCP 445 on Windows by stopping Windows file sharing (the
// "Server" service and the SMB drivers below it), or starts it again. This is an
// explicit user action; Bootbeam never touches the service on its own.
func (a *App) hSMBPort(w http.ResponseWriter, r *http.Request) {
	if runtime.GOOS != "windows" {
		http.Error(w, "Windows file sharing is only managed on Windows", http.StatusBadRequest)
		return
	}
	var req struct {
		Action string `json:"action"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	switch req.Action {
	case "free":
		a.mu.Lock()
		active, winSMB := a.smbActive, a.st.Config.WinSMB
		a.mu.Unlock()
		if active {
			http.Error(w, "Bootbeam is already using port 445.", http.StatusConflict)
			return
		}
		if winSMB {
			http.Error(w, "Windows sharing mode is on; turn it off instead.", http.StatusConflict)
			return
		}
		stopped := false
		if portBusy("445") {
			if err := stopServerService(); err != nil {
				http.Error(w, "could not free port 445: "+err.Error(), http.StatusInternalServerError)
				return
			}
			stopped = true
		}
		a.mu.Lock()
		if stopped {
			a.st.Config.ServerStopped = true
		}
		a.smbPortBusy = false
		a.saveLocked()
		a.mu.Unlock()
		a.ensureSMB()
	case "restore":
		a.mu.Lock()
		active := a.smbActive
		a.mu.Unlock()
		if active {
			http.Error(w, "Bootbeam is using port 445 right now. Stop the server first, then restore Windows file sharing.", http.StatusConflict)
			return
		}
		if err := startServerService(); err != nil {
			http.Error(w, "could not start Windows file sharing: "+err.Error(), http.StatusInternalServerError)
			return
		}
		a.mu.Lock()
		a.st.Config.ServerStopped = false
		a.saveLocked()
		a.mu.Unlock()
	default:
		http.Error(w, "bad action", http.StatusBadRequest)
		return
	}
	a.notify()
	writeJSON(w, map[string]string{})
}

// hWinSMB switches Windows installs between Bootbeam's built-in share and this
// computer's own file sharing. In Windows mode Bootbeam mounts the ISO and makes
// a read-only share for each image; Windows owns port 445, so the built-in
// share stays off.
func (a *App) hWinSMB(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if runtime.GOOS != "windows" {
		http.Error(w, "Windows file sharing is only available on Windows", http.StatusBadRequest)
		return
	}
	var req struct {
		On bool `json:"on"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	a.mu.Lock()
	wasRunning := a.running
	wasWin := a.st.Config.WinSMB
	wasStopped := a.st.Config.ServerStopped
	user, pass := a.st.Config.WinSMBUser, a.st.Config.WinSMBPass
	a.st.Config.WinSMB = req.On
	a.saveLocked()
	a.mu.Unlock()

	// Rebuild the network services around the new owner of port 445.
	if wasRunning {
		a.stopNetboot()
	}
	var err error
	if req.On {
		var started bool
		started, err = ensureWindowsSMB(user, pass)
		if err == nil {
			a.mu.Lock()
			a.st.Config.ServerStopped = false
			if started {
				a.winSMBStartedService = true
			}
			a.saveLocked()
			a.mu.Unlock()
		} else if started {
			// Windows sharing did start, but the account or a share could not
			// be prepared. Undo it so the old mode gets port 445 back.
			if undoErr := stopServerService(); undoErr != nil {
				err = fmt.Errorf("%w (and Windows file sharing could not be stopped again: %v)", err, undoErr)
			}
		}
	} else {
		a.mu.Lock()
		started := a.winSMBStartedService
		a.winSMBStartedService = false
		a.mu.Unlock()
		// Give port 445 back when Bootbeam started Windows sharing for this
		// mode, or when the built-in share needs it again.
		needBuiltin := a.wantBuiltinSMB()
		if portBusy("445") && (started || needBuiltin) {
			// SmbShare cannot change shares once the Server service is
			// stopped, so take Bootbeam's shares down first. The mounted ISOs
			// stay until the stop succeeds, so a failed stop can put the
			// shares back the way they were.
			a.windowsSMBUnshare()
			if e := stopServerService(); e != nil {
				err = e
				if needBuiltin {
					err = fmt.Errorf("could not give port 445 back to Bootbeam: %w", e)
				}
				if errors.Is(e, errSMBStopPending) {
					// Windows is still shutting the services down. Do not
					// restart them or touch the shares; make the next boot
					// set them up again once it has settled.
					a.windowsSMBInvalidate()
				} else {
					a.windowsSMBRestoreShares()
				}
			} else {
				a.mu.Lock()
				a.st.Config.ServerStopped = true
				a.saveLocked()
				a.mu.Unlock()
				a.windowsSMBReleaseMounts()
			}
		} else {
			// Windows sharing stays up (or Bootbeam never started it); just
			// drop Bootbeam's shares and the ISO mounts it made.
			a.windowsSMBStop()
		}
	}
	if err != nil {
		// Put the previous mode back, including who owns port 445, and start
		// its network services again before reporting the problem.
		a.mu.Lock()
		a.st.Config.WinSMB = wasWin
		a.st.Config.ServerStopped = wasStopped
		a.saveLocked()
		a.mu.Unlock()
		if wasRunning {
			a.startNetboot()
		}
		a.notify()
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if wasRunning {
		if e := a.startNetboot(); e != nil {
			a.notify()
			http.Error(w, e.Error(), http.StatusInternalServerError)
			return
		}
	}
	a.notify()
	writeJSON(w, map[string]any{"on": req.On})
}

// imageView is an image as the web page sees it, plus what only the server can
// work out: the Windows PE image that actually runs Setup for a Windows
// 2000/XP/2003 image.
type imageView struct {
	*Image
	PE    string `json:"pe,omitempty"`    // Windows PE that actually runs Setup
	PERec string `json:"peRec,omitempty"` // recommended Windows PE for this media
	PEErr string `json:"peErr,omitempty"` // why the saved Windows PE cannot be used
	SBOK  bool   `json:"sbOk"`            // can boot with UEFI Secure Boot on
	SBWhy string `json:"sbWhy,omitempty"` // why not
}

func (a *App) hImages(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		a.mu.Lock()
		imgs := append([]*Image(nil), a.st.Images...)
		a.mu.Unlock()
		views := make([]imageView, 0, len(imgs))
		for _, im := range imgs {
			v := imageView{Image: im}
			v.SBOK, v.SBWhy = secureBootOK(im)
			if im.Mode == "winnt32" {
				if rec := a.peRecommendedFor(im); rec != nil {
					v.PERec = rec.ID
				}
				if pe, err := a.peSourceFor(im); err == nil {
					v.PE = pe.ID
				} else {
					v.PEErr = err.Error()
				}
			}
			views = append(views, v)
		}
		writeJSON(w, views)
	case http.MethodPost: // add an ISO that already sits on this computer
		var req struct {
			Path string `json:"path"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		p := strings.Trim(strings.TrimSpace(req.Path), `"'`)
		abs, err := filepath.Abs(p)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		img, err := a.addISO(abs, true)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		a.ensureSMB()
		writeJSON(w, img)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *App) addISO(p string, linked bool) (*Image, error) {
	st, err := os.Stat(p)
	if err != nil {
		return nil, errors.New("file or folder not found: " + p)
	}
	folder := st.IsDir()
	iso, err := openISO(p)
	if err != nil {
		return nil, err
	}
	base := strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
	size := st.Size()
	if folder {
		base, size, linked = filepath.Base(p), dirTreeSize(p), true
	}
	name, rc := detect(iso, base)
	if folder {
		if ok, why := folderBootable(rc); !ok {
			iso.close()
			return nil, errors.New("this folder cannot be started from the network: " + why)
		}
	}
	img := &Image{
		ID: randHex(4), Name: name, Path: p, Size: size, Linked: linked, Folder: folder,
		Distro: rc.Distro, Mode: rc.Mode, Kernel: rc.Kernel, Initrds: rc.Initrds,
		Wim: rc.Wim, HookOK: rc.HookOK, Hook: rc.Hook, ArchHook: rc.ArchHook, SuseNFS: rc.SuseNFS, NixLoop: rc.NixLoop, DebLoop: rc.DebLoop, PVE: rc.PVE, HookArgs: rc.HookArgs, Args: rc.Args, SMBArgs: rc.SMBArgs, NFSArgs: rc.NFSArgs, UseNFS: rc.UseNFS, NFSChoiceSet: true, Note: rc.Note, Added: time.Now(),
	}
	if folder {
		img.HookOK, img.Hook = false, false // the RAM download needs the ISO file
	}
	if img.Mode == "wimboot" {
		img.Arch = windowsArch(iso)
	}
	if img.Mode == "winnt32" {
		img.Arch = risArch(iso)
	}
	a.mu.Lock()
	a.isos[img.ID] = iso
	a.st.Images = append(a.st.Images, img)
	a.saveLocked()
	a.mu.Unlock()
	a.notify()
	return img, nil
}

const minVirtualDiskSize = int64(1 << 30)
const maxVirtualDiskSize = int64(2 << 40)

func (a *App) hDisks(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		a.mu.Lock()
		disks := make([]Disk, 0, len(a.st.Disks))
		for _, d := range a.st.Disks {
			if d != nil {
				disks = append(disks, *d)
			}
		}
		a.mu.Unlock()
		writeJSON(w, a.diskViews(disks))
	case http.MethodPost:
		var req struct {
			Name   string `json:"name"`
			SizeGB int64  `json:"sizeGb"`
			Path   string `json:"path"`
			Format string `json:"format"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		name := strings.TrimSpace(req.Name)
		path := strings.Trim(strings.TrimSpace(req.Path), `"'`)
		disk := &Disk{ID: "disk-" + randHex(6), Name: name, Attached: true, Created: time.Now()}
		if path != "" {
			abs, err := filepath.Abs(path)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			size, format, err := inspectDiskImage(abs)
			if err != nil {
				http.Error(w, "could not add disk image: "+err.Error(), http.StatusBadRequest)
				return
			}
			disk.Size, disk.Path, disk.Linked, disk.Format = size, abs, true, format
			if name == "" {
				name = strings.TrimSuffix(filepath.Base(abs), filepath.Ext(abs))
				disk.Name = name
			}
		} else {
			format, err := normalizeDiskFormatChoice(req.Format)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if req.SizeGB < 1 || req.SizeGB > maxVirtualDiskSize/(1<<30) {
				http.Error(w, "disk size must be between 1 and 2048 GB", http.StatusBadRequest)
				return
			}
			disk.Size = req.SizeGB << 30
			disk.Format = format
			disk.Path = managedDiskPath(a.dir, disk.ID, format)
			if err := os.MkdirAll(filepath.Dir(disk.Path), 0o755); err != nil {
				http.Error(w, "could not create virtual disk: "+err.Error(), http.StatusInternalServerError)
				return
			}
			if err := createDiskImage(disk.Path, disk.Size, format); err != nil {
				os.Remove(disk.Path)
				http.Error(w, "could not create virtual disk: "+err.Error(), http.StatusInternalServerError)
				return
			}
		}
		if name == "" || len(name) > 80 || strings.ContainsAny(name, "\r\n\x00") {
			if !disk.Linked {
				os.Remove(disk.Path)
			}
			http.Error(w, "enter a disk name (up to 80 characters)", http.StatusBadRequest)
			return
		}
		a.mu.Lock()
		if disk.Linked {
			for _, existing := range a.st.Disks {
				if existing != nil && strings.EqualFold(filepath.Clean(existing.Path), filepath.Clean(disk.Path)) {
					a.mu.Unlock()
					http.Error(w, "that disk image is already registered", http.StatusConflict)
					return
				}
			}
			if a.st.DiskSources == nil {
				a.st.DiskSources = map[string]string{}
			}
			a.st.DiskSources[disk.ID] = disk.Path
		}
		a.st.Disks = append(a.st.Disks, disk)
		a.saveLocked()
		a.mu.Unlock()
		a.ensureSMB()
		writeJSON(w, disk)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *App) hDisk(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/disks/")
	if parts := strings.Split(rest, "/"); len(parts) >= 3 && parts[1] == "overlays" {
		switch {
		case len(parts) == 3 && parts[2] != "":
			a.hDiskOverlay(w, r, parts[0], parts[2], false)
		case len(parts) == 4 && parts[2] != "" && parts[3] == "commit":
			a.hDiskOverlay(w, r, parts[0], parts[2], true)
		case len(parts) == 4 && parts[2] != "" && parts[3] == "prepare":
			a.hDiskPrepare(w, r, parts[0], parts[2])
		default:
			http.NotFound(w, r)
		}
		return
	}
	id := rest
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodPatch:
		var req struct {
			SizeGB   *int64 `json:"sizeGb"`
			Attached *bool  `json:"attached"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if req.SizeGB == nil && req.Attached == nil {
			http.Error(w, "provide a size or attached setting", http.StatusBadRequest)
			return
		}
		a.mu.Lock()
		var disk *Disk
		for _, d := range a.st.Disks {
			if d != nil && d.ID == id {
				disk = d
				break
			}
		}
		if disk == nil {
			a.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		if req.SizeGB != nil {
			if disk.Linked {
				a.mu.Unlock()
				http.Error(w, "resizing a linked disk image is disabled; create a managed disk instead", http.StatusBadRequest)
				return
			}
			if disk.Format != "" && disk.Format != diskFormatVHDFixed {
				a.mu.Unlock()
				http.Error(w, "only fixed VHD managed disks can be resized; create a larger disk and register it separately", http.StatusBadRequest)
				return
			}
			if disk.Attached {
				a.mu.Unlock()
				http.Error(w, "detach the disk before resizing it", http.StatusConflict)
				return
			}
			if a.diskHasOverlays(disk.ID) {
				a.mu.Unlock()
				http.Error(w, "this disk already has client overlays; create a larger disk and register it separately", http.StatusConflict)
				return
			}
			if *req.SizeGB < 1 || *req.SizeGB > maxVirtualDiskSize/(1<<30) {
				a.mu.Unlock()
				http.Error(w, "disk size must be between 1 and 2048 GB", http.StatusBadRequest)
				return
			}
			newSize := *req.SizeGB << 30
			if newSize < disk.Size {
				a.mu.Unlock()
				http.Error(w, "shrinking disks is disabled to prevent data loss", http.StatusBadRequest)
				return
			}
			err := resizeDiskImage(disk.Path, disk.Size, newSize)
			if err != nil {
				a.mu.Unlock()
				http.Error(w, "could not resize virtual disk: "+err.Error(), http.StatusInternalServerError)
				return
			}
			disk.Size = newSize
		}
		if req.Attached != nil {
			if !*req.Attached && disk.Attached && a.diskOverlayInUse(id) {
				a.mu.Unlock()
				http.Error(w, "disconnect iSCSI clients using this disk before detaching it", http.StatusConflict)
				return
			}
			disk.Attached = *req.Attached
			if !disk.Attached {
				for mac, target := range a.st.Remember {
					if target == id {
						delete(a.st.Remember, mac)
					}
				}
				for mac, target := range a.st.BootOne {
					if target == id {
						delete(a.st.BootOne, mac)
					}
				}
				for mac, target := range a.st.DiskAssignments {
					if target == id {
						delete(a.st.DiskAssignments, mac)
					}
				}
				if a.st.NextBoot == id {
					a.st.NextBoot = ""
				}
			}
		}
		a.saveLocked()
		out := *disk
		a.mu.Unlock()
		a.ensureSMB()
		a.notify()
		writeJSON(w, out)
	case http.MethodDelete:
		a.mu.Lock()
		var disk *Disk
		kept := make([]*Disk, 0, len(a.st.Disks))
		for _, d := range a.st.Disks {
			if d != nil && d.ID == id {
				disk = d
			} else {
				kept = append(kept, d)
			}
		}
		if disk == nil {
			a.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		if a.diskOverlayInUse(id) {
			a.mu.Unlock()
			http.Error(w, "disconnect iSCSI clients using this disk before deleting it", http.StatusConflict)
			return
		}
		a.st.Disks = kept
		delete(a.st.DiskSources, id)
		for mac, target := range a.st.Remember {
			if target == id {
				delete(a.st.Remember, mac)
			}
		}
		for mac, target := range a.st.BootOne {
			if target == id {
				delete(a.st.BootOne, mac)
			}
		}
		for mac, target := range a.st.DiskAssignments {
			if target == id {
				delete(a.st.DiskAssignments, mac)
			}
		}
		if a.st.NextBoot == id {
			a.st.NextBoot = ""
		}
		a.saveLocked()
		path := disk.Path
		overlayDir, safeOverlayDir := diskOverlayDir(a.dir, disk.ID)
		a.mu.Unlock()
		if !disk.Linked {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				http.Error(w, "disk was detached but its file could not be removed: "+err.Error(), http.StatusInternalServerError)
				return
			}
		}
		if safeOverlayDir {
			if err := os.RemoveAll(overlayDir); err != nil {
				http.Error(w, "disk was removed but its client overlays could not be deleted: "+err.Error(), http.StatusInternalServerError)
				return
			}
		}
		a.ensureSMB()
		a.notify()
		writeJSON(w, map[string]string{})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// hDiskOverlay saves one client's overlay into the disk's base VHD or deletes
// the overlay. Both operations require that no iSCSI client is using the disk
// and block new logins until they finish.
func (a *App) hDiskOverlay(w http.ResponseWriter, r *http.Request, diskID, macValue string, commit bool) {
	if commit {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
	} else if r.Method != http.MethodDelete {
		http.Error(w, "DELETE only", http.StatusMethodNotAllowed)
		return
	}
	mac, ok := normalizeOverlayMAC(macValue)
	if !ok {
		http.Error(w, "invalid client MAC address", http.StatusBadRequest)
		return
	}
	a.mu.Lock()
	var disk *Disk
	for _, d := range a.st.Disks {
		if d != nil && d.ID == diskID {
			disk = d
			break
		}
	}
	if disk == nil {
		a.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	if commit && disk.Linked {
		a.mu.Unlock()
		http.Error(w, "linked disk images are read-only; only managed disks can be updated", http.StatusConflict)
		return
	}
	path, size := disk.Path, disk.Size
	a.cowMu.Lock()
	if a.cowBusy[diskID] {
		a.cowMu.Unlock()
		a.mu.Unlock()
		http.Error(w, "another overlay update is already running for this disk", http.StatusConflict)
		return
	}
	if a.diskOverlayRefsLocked(diskID) {
		a.cowMu.Unlock()
		a.mu.Unlock()
		http.Error(w, "disconnect all iSCSI clients using this disk first", http.StatusConflict)
		return
	}
	if a.cowBusy == nil {
		a.cowBusy = map[string]bool{}
	}
	a.cowBusy[diskID] = true
	a.cowMu.Unlock()
	a.mu.Unlock()
	busy := true
	releaseBusy := func() {
		if !busy {
			return
		}
		busy = false
		a.cowMu.Lock()
		delete(a.cowBusy, diskID)
		a.cowMu.Unlock()
	}
	defer releaseBusy()

	dir, safe := diskOverlayDir(a.dir, diskID)
	if !safe {
		http.Error(w, "invalid disk identifier", http.StatusInternalServerError)
		return
	}
	overlayPath := filepath.Join(dir, mac+".cow")
	changed, err := inspectCOWOverlay(overlayPath, size)
	if err != nil {
		if os.IsNotExist(err) {
			http.NotFound(w, r)
		} else {
			http.Error(w, "could not read client overlay: "+err.Error(), http.StatusInternalServerError)
		}
		return
	}
	if !commit {
		if err := os.Remove(overlayPath); err != nil {
			http.Error(w, "could not delete client overlay: "+err.Error(), http.StatusInternalServerError)
			return
		}
		releaseBusy()
		a.notify()
		writeJSON(w, map[string]any{"mac": mac, "discardedBlocks": changed})
		return
	}
	if changed == 0 {
		http.Error(w, "this client overlay has no changes to save", http.StatusConflict)
		return
	}
	saved, err := commitCOWOverlay(path, overlayPath, size)
	if err != nil {
		http.Error(w, "could not save overlay into the disk image: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := os.Remove(overlayPath); err != nil {
		http.Error(w, "overlay was saved into the disk image but could not be removed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	releaseBusy()
	a.notify()
	writeJSON(w, map[string]any{"mac": mac, "savedBlocks": saved})
}

// hImageOrder saves the order of the Images page, which is also the order of
// the boot menu. The body is {"ids":[...]} listing every current image once.
func (a *App) hImageOrder(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	a.mu.Lock()
	if len(req.IDs) != len(a.st.Images) {
		a.mu.Unlock()
		http.Error(w, "send every image id exactly once", http.StatusBadRequest)
		return
	}
	byID := make(map[string]*Image, len(a.st.Images))
	for _, im := range a.st.Images {
		byID[im.ID] = im
	}
	ordered := make([]*Image, 0, len(req.IDs))
	seen := make(map[string]bool, len(req.IDs))
	for _, id := range req.IDs {
		im := byID[id]
		if im == nil || seen[id] {
			a.mu.Unlock()
			http.Error(w, "send every image id exactly once", http.StatusBadRequest)
			return
		}
		seen[id] = true
		ordered = append(ordered, im)
	}
	a.st.Images = ordered
	a.saveLocked()
	a.mu.Unlock()
	a.notify()
	writeJSON(w, map[string]string{})
}

// hImage: DELETE removes an image, PATCH switches the compatibility hook or
// sets the SMB share used for Windows Setup.
func (a *App) hImage(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/images/")
	if r.Method == http.MethodPatch {
		var req struct {
			Name         *string        `json:"name"`
			Hook         *bool          `json:"hook"`
			Drivers      *bool          `json:"drivers"`
			XPDrivers    *bool          `json:"xpDrivers"`
			LoadRAM      *bool          `json:"loadRam"`
			NoRAMCopy    *bool          `json:"noRamCopy"`
			BypassChecks *bool          `json:"bypassChecks"`
			UseNFS       *bool          `json:"useNfs"`
			Share        *string        `json:"share"`
			ShareUser    *string        `json:"shareUser"`
			SharePass    *string        `json:"sharePass"`
			PEImage      *string        `json:"peImage"`
			Unattend     *Unattend      `json:"unattend"`
			LinuxAuto    *LinuxUnattend `json:"linuxAuto"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		share := ""
		if req.Share != nil {
			share = strings.TrimSpace(*req.Share)
			if share != "" {
				share = strings.ReplaceAll(share, "/", `\`)
				if !strings.HasPrefix(share, `\\`) {
					http.Error(w, `the install share must look like \\server\share`, http.StatusBadRequest)
					return
				}
				share = strings.TrimRight(share, `\`)
			}
		}
		a.mu.Lock()
		var found *Image
		for _, im := range a.st.Images {
			if im.ID == id {
				found = im
			}
		}
		if found == nil {
			a.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		if req.Name != nil {
			if err := a.renameImageLocked(found, *req.Name); err != nil {
				a.mu.Unlock()
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		if req.Hook != nil && *req.Hook && !found.HookOK {
			a.mu.Unlock()
			http.Error(w, "the compatibility hook only works for Ubuntu-family (casper) images", http.StatusBadRequest)
			return
		}
		if req.Hook != nil {
			found.Hook = *req.Hook
			found.NFSChoiceSet = true
			if *req.Hook {
				found.UseNFS = false
			}
		}
		if req.Drivers != nil {
			if *req.Drivers && found.Mode != "wimboot" && found.Mode != "winnt32" {
				a.mu.Unlock()
				http.Error(w, "drivers can only be added to Windows images", http.StatusBadRequest)
				return
			}
			found.Drivers = *req.Drivers
		}
		if req.XPDrivers != nil {
			if *req.XPDrivers && !xpDriversAllowed(found) {
				a.mu.Unlock()
				http.Error(w, "the ISO's own drivers can only be loaded in 32-bit Windows PE for Windows 2000/XP/2003 images", http.StatusBadRequest)
				return
			}
			found.XPDrivers = *req.XPDrivers
		}
		if req.BypassChecks != nil {
			if *req.BypassChecks && !isWindows11(found) {
				a.mu.Unlock()
				http.Error(w, "only Windows 11 images have these checks", http.StatusBadRequest)
				return
			}
			found.BypassChecks = *req.BypassChecks
		}
		if req.NoRAMCopy != nil {
			if *req.NoRAMCopy && found.Distro != puppyDistro {
				a.mu.Unlock()
				http.Error(w, "only Puppy Linux images have this choice", http.StatusBadRequest)
				return
			}
			found.NoRAMCopy = *req.NoRAMCopy
		}
		if req.LoadRAM != nil {
			if *req.LoadRAM && (found.Mode != "sanboot" || found.Folder) {
				a.mu.Unlock()
				http.Error(w, "Load ISO into RAM is only available for unrecognized images that Bootbeam boots directly", http.StatusBadRequest)
				return
			}
			found.LoadRAM = *req.LoadRAM
		}
		if req.UseNFS != nil {
			if *req.UseNFS && (found.Mode != "linux" || found.NFSArgs == "") {
				a.mu.Unlock()
				http.Error(w, "NFS boot is not available for this image", http.StatusBadRequest)
				return
			}
			found.UseNFS = *req.UseNFS
			found.NFSChoiceSet = true
		}
		if req.Share != nil {
			found.Share = share
			if share == "" {
				found.ShareUser = ""
				found.SharePass = ""
			}
		}
		if req.ShareUser != nil {
			found.ShareUser = strings.TrimSpace(*req.ShareUser)
		}
		if req.SharePass != nil {
			found.SharePass = *req.SharePass
		}
		if req.PEImage != nil {
			pe := strings.TrimSpace(*req.PEImage)
			if pe != "" {
				if found.Mode != "winnt32" {
					a.mu.Unlock()
					http.Error(w, "only Windows 2000/XP/2003 images choose the Windows PE that runs winnt32 (Vista and later use their own)", http.StatusBadRequest)
					return
				}
				want := found.Arch
				if want == "" {
					want = "x86"
				}
				ok := false
				for _, cand := range a.st.Images {
					if cand.ID == pe && cand.Mode == "wimboot" && len(cand.Wim) > 0 && cand.Arch == want {
						ok = true
						break
					}
				}
				if !ok {
					a.mu.Unlock()
					http.Error(w, "that image is not a "+bitsWord(want)+" Windows installer, so it cannot provide Windows PE", http.StatusBadRequest)
					return
				}
			}
			found.PEImage = pe
		}
		if req.Unattend != nil {
			u := *req.Unattend
			if u.On && found.Mode != "wimboot" {
				a.mu.Unlock()
				http.Error(w, "automatic install only works for Windows images", http.StatusBadRequest)
				return
			}
			u.Version = strings.TrimSpace(u.Version)
			if u.Version == "10" { // the same as the default
				u.Version = ""
			}
			if u.Version != "" && u.Version != "7" {
				a.mu.Unlock()
				http.Error(w, "unknown Windows version", http.StatusBadRequest)
				return
			}
			u.ProductKey = strings.TrimSpace(u.ProductKey)
			u.Computer = strings.TrimSpace(u.Computer)
			u.Locale = normalizeCurrent(u.Locale)
			u.TimeZone = normalizeCurrent(u.TimeZone)
			u.User = strings.TrimSpace(u.User)
			if u.Index < 0 || u.Index > 50 {
				a.mu.Unlock()
				http.Error(w, "the image index must be between 1 and 50", http.StatusBadRequest)
				return
			}
			found.Unattend = &u
		}
		if req.LinuxAuto != nil {
			la := *req.LinuxAuto
			la.Packages = append([]string(nil), la.Packages...)
			if err := validateLinuxUnattend(found, &la); err != nil {
				a.mu.Unlock()
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			found.LinuxAuto = &la
		}
		a.saveLocked()
		a.mu.Unlock()
		a.ensureSMB()
		a.notify()
		writeJSON(w, map[string]string{})
		return
	}
	if r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	a.mu.Lock()
	keep := []*Image{}
	var gone *Image
	for _, im := range a.st.Images {
		if im.ID == id {
			gone = im
		} else {
			keep = append(keep, im)
		}
	}
	a.st.Images = keep
	// A deleted image must not stay chosen for any computer.
	for mac, iid := range a.st.Remember {
		if iid == id {
			delete(a.st.Remember, mac)
		}
	}
	for mac, iid := range a.st.BootOne {
		if iid == id {
			delete(a.st.BootOne, mac)
		}
	}
	if a.st.NextBoot == id {
		a.st.NextBoot = ""
	}
	if iso, ok := a.isos[id]; ok {
		iso.close()
		delete(a.isos, id)
	}
	a.saveLocked()
	a.mu.Unlock()
	a.xpdForget(id)
	a.dropPVEInitrds(id)
	a.windowsSMBForget(id)
	if gone != nil && !gone.Linked && !gone.Folder {
		os.Remove(gone.Path)
	}
	a.ensureSMB()
	a.notify()
	writeJSON(w, map[string]string{})
}

// hUpload streams the request body straight to disk (ISOs are big).
func (a *App) hUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		http.Error(w, "PUT only", http.StatusMethodNotAllowed)
		return
	}
	name := filepath.Base(r.URL.Query().Get("name"))
	if !strings.HasSuffix(strings.ToLower(name), ".iso") {
		http.Error(w, "only .iso files are supported", http.StatusBadRequest)
		return
	}
	dir := filepath.Join(a.dir, "images")
	dst := filepath.Join(dir, name)
	ext := filepath.Ext(name)
	for n := 1; ; n++ {
		if _, err := os.Stat(dst); err != nil {
			break
		}
		dst = filepath.Join(dir, fmt.Sprintf("%s-%d%s", strings.TrimSuffix(name, ext), n, ext))
	}
	tmp := dst + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_, err = io.Copy(f, r.Body)
	f.Close()
	if err != nil {
		os.Remove(tmp)
		http.Error(w, "upload interrupted: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	img, err := a.addISO(dst, false)
	if err != nil {
		os.Remove(dst)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, img)
}

func (a *App) hClients(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	list := make([]Client, len(a.clients))
	for i, c := range a.clients {
		list[i] = *c
		// Attach live read progress; a finished install stops being updated,
		// so a transfer older than a few minutes is left out.
		if t := a.transfers[c.IP]; t != nil && time.Since(t.last) < 3*time.Minute {
			cp := *t
			list[i].Transfer = &cp
		}
		// A helper only counts as connected while it is still polling.
		if ag := a.agents[c.MAC]; ag != nil && time.Since(ag.last) < 20*time.Second {
			list[i].Agent = true
			list[i].ScreenW, list[i].ScreenH = ag.w, ag.h
			list[i].Capture = a.captureInfoLocked(c.MAC)
		}
		macKey := strings.ToLower(c.MAC)
		if id := a.st.BootOne[macKey]; id != "" {
			if id != bootMenuOnce {
				list[i].NextBoot = id
			}
		}
		if id := a.st.Remember[macKey]; id != "" {
			list[i].Assigned = id
		}
		if assignmentMAC, ok := normalizeClientMAC(c.MAC); ok {
			list[i].AssignedDisk = a.st.DiskAssignments[assignmentMAC]
		}
	}
	a.mu.Unlock()
	writeJSON(w, list)
}

// hEvents is a Server-Sent-Events stream: the page refreshes whenever it pings.
func (a *App) hEvents(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	ch := make(chan struct{}, 1)
	a.mu.Lock()
	a.subs[ch] = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.subs, ch)
		a.mu.Unlock()
	}()
	fmt.Fprint(w, "data: hello\n\n")
	fl.Flush()
	tick := time.NewTicker(20 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-a.shutdown:
			return
		case <-ch:
			fmt.Fprint(w, "data: update\n\n")
		case <-tick.C:
			fmt.Fprint(w, ": ping\n\n")
		}
		fl.Flush()
	}
}

// ---------- PXE client side ----------

func (a *App) hBoot(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	// sb=1 tells the menu that Secure Boot is on, so it can grey out what cannot
	// run. Every step is allowed to fail: BIOS and older loaders simply leave sb 0.
	io.WriteString(w, "#!ipxe\nset sb 0\nisset ${efi/SecureBoot:uint8} || goto sbdone\niseq ${efi/SecureBoot:uint8} 1 || goto sbdone\nset sb 1\n:sbdone\n")
	io.WriteString(w, nicReport(r.Host))
	fmt.Fprintf(w, "chain http://%s/menu.ipxe?mac=${net0/mac}&arch=${buildarch}&platform=${platform}&sb=${sb} || exit\n", r.Host)
}

var menuClean = strings.NewReplacer("$", "", "\n", " ", "\r", " ", "{", "(", "}", ")")

func (a *App) hMenu(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	mac := strings.ToLower(strings.TrimSpace(q.Get("mac")))
	assignmentMAC, validMAC := normalizeClientMAC(mac)
	if validMAC {
		mac = assignmentMAC
	}
	arch := strings.TrimSpace(q.Get("platform") + " " + q.Get("arch"))
	sb := q.Get("sb") == "1" // the computer has UEFI Secure Boot turned on
	a.touch(ip, mac, arch, "Viewing the boot menu", "")

	base := "http://" + r.Host
	a.mu.Lock()
	imgs := append([]*Image(nil), a.st.Images...)
	disks := make([]*Disk, 0, len(a.st.Disks))
	for _, disk := range a.st.Disks {
		if disk != nil && disk.Attached {
			disks = append(disks, disk)
		}
	}
	// A computer chosen in the dashboard starts at once, without the menu.
	// The choice is used once, so a failed install does not loop back into it.
	var direct *Image
	var directDisk *Disk
	var assignedDisk *Disk
	if diskID := a.st.DiskAssignments[assignmentMAC]; diskID != "" {
		for _, disk := range disks {
			if disk.ID == diskID {
				assignedDisk = disk
				break
			}
		}
	}
	// usual is what this computer starts by itself on every boot: its
	// remembered image or disk, otherwise its assigned disk. The scripts below
	// return to the menu with skip=<usual>, so that a target that failed is not
	// started again at once and the menu stays open when it reloads itself.
	usual := a.st.Remember[mac]
	if usual == "" && assignedDisk != nil {
		usual = assignedDisk.ID
	}
	menuURL := base + "/menu.ipxe?mac=${net0/mac}&arch=${buildarch}&platform=${platform}&sb=${sb}"
	if usual != "" {
		menuURL += "&skip=" + url.QueryEscape(usual)
	}
	forceMenu := false
	cleared := false
	var captureIm *Image
	if id := a.st.BootOne[mac]; id != "" {
		if id == bootMenuOnce {
			forceMenu = true
		} else if strings.HasPrefix(id, bootCapturePrefix) {
			for _, im := range imgs {
				if im.ID == strings.TrimPrefix(id, bootCapturePrefix) && im.Mode == "wimboot" {
					captureIm = im
				}
			}
			forceMenu = captureIm == nil
		} else {
			for _, im := range imgs {
				if im.ID == id {
					direct = im
					break
				}
			}
			if direct == nil {
				for _, disk := range disks {
					if disk.ID == id {
						directDisk = disk
						break
					}
				}
			}
		}
		delete(a.st.BootOne, mac)
		cleared = true
	}
	skipUsual := usual != "" && q.Get("skip") == usual
	if !forceMenu && !skipUsual && direct == nil && directDisk == nil {
		// A remembered computer always starts its image and never sees the
		// menu, unless that just failed. This is not cleared here: it stays
		// until it is forgotten.
		if id := a.st.Remember[mac]; id != "" {
			for _, im := range imgs {
				if im.ID == id {
					direct = im
					break
				}
			}
			if direct == nil {
				for _, disk := range disks {
					if disk.ID == id {
						directDisk = disk
						break
					}
				}
			}
		}
	}
	if !forceMenu && direct == nil && directDisk == nil && a.st.NextBoot != "" {
		for _, im := range imgs {
			if im.ID == a.st.NextBoot {
				direct = im
				break
			}
		}
		if direct == nil {
			for _, disk := range disks {
				if disk.ID == a.st.NextBoot {
					directDisk = disk
					break
				}
			}
		}
		a.st.NextBoot = ""
		cleared = true
	}
	if !forceMenu && !skipUsual && direct == nil && directDisk == nil && assignedDisk != nil {
		directDisk = assignedDisk
	}
	if cleared {
		a.saveLocked()
	}
	a.mu.Unlock()
	if sb && direct != nil {
		if ok, why := secureBootOK(direct); !ok {
			a.touch(ip, mac, arch, direct.Name+": "+why+" (showing the menu instead)", direct.Name)
			direct = nil
		}
	}

	// A disk nothing was installed on yet cannot start: show the menu, where an
	// installer can be picked.
	emptyDisk := ""
	if directDisk != nil && a.diskIsBlank(directDisk, mac) {
		emptyDisk = menuClean.Replace(directDisk.Name)
		a.touch(ip, mac, arch, "Virtual disk "+directDisk.Name+" is empty (showing the menu to choose an installer)", "")
		directDisk = nil
	}

	w.Header().Set("Content-Type", "text/plain")
	if captureIm != nil {
		a.touch(ip, mac, arch, "Starting capture mode (chosen in Bootbeam)", captureIm.Name)
		var b strings.Builder
		b.WriteString("#!ipxe\nimgfree\n")
		if a.writeCaptureBoot(&b, captureIm, base) {
			fmt.Fprintf(&b, ":failed\necho Boot failed. Press any key to return to the boot menu.\nprompt\nchain %s || exit\n", menuURL)
			io.WriteString(w, b.String())
			return
		}
	}
	if direct != nil && bootableImage(direct) {
		a.touch(ip, mac, arch, "Starting "+direct.Name+" (chosen in Bootbeam)", direct.Name)
		var b strings.Builder
		b.WriteString("#!ipxe\nimgfree\n")
		attach := assignedDisk != nil && installsToSAN(direct)
		if attach && !writeDiskAttach(&b, assignedDisk, hostOnly(r.Host), a.iscsiPort(), mac) {
			b.WriteString("echo Could not attach this computer's assigned iSCSI disk.\ngoto failed\n")
			io.WriteString(w, b.String())
			return
		}
		if attach {
			direct = withSANDisk(direct)
		}
		if a.writeImageBoot(&b, direct, base) {
			fmt.Fprintf(&b, ":failed\necho Boot failed. Press any key to return to the boot menu.\nprompt\nchain %s || exit\n", menuURL)
			io.WriteString(w, b.String())
			return
		}
	}
	if directDisk != nil {
		a.touch(ip, mac, arch, "Starting virtual disk "+directDisk.Name+" (chosen in Bootbeam)", directDisk.Name)
		var b strings.Builder
		b.WriteString("#!ipxe\nimgfree\n")
		if writeDiskBoot(&b, directDisk, hostOnly(r.Host), a.iscsiPort(), mac) {
			fmt.Fprintf(&b, ":failed\necho Disk boot failed. Press any key to return to the boot menu.\nprompt\nchain %s || exit\n", menuURL)
			io.WriteString(w, b.String())
			return
		}
	}

	var head, body strings.Builder
	// Clear images left behind by a previous menu pick (a failed boot returns
	// here). iPXE concatenates every registered image into the initrd it hands
	// over, so stale files would otherwise be mixed into the next CPIO.
	head.WriteString("#!ipxe\n:start\nimgfree\n")
	head.WriteString(menuLook(base))
	head.WriteString("menu Bootbeam  -  choose what to boot\n")
	if emptyDisk != "" {
		fmt.Fprintf(&head, "item --gap -- The disk %s is empty. Choose an installer:\n", emptyDisk)
	}
	var capHead strings.Builder // the Capture sub menu
	firstImg := true
	for _, im := range imgs {
		if !bootableImage(im) {
			continue
		}
		label := a.imageLabel(im)
		if firstImg {
			head.WriteString("item --gap -- Install and live systems\n")
			firstImg = false
		}
		if sb {
			if ok, why := secureBootOK(im); !ok {
				// A gap line cannot be selected, so the entry is shown but dead.
				fmt.Fprintf(&head, "item --gap --   %s - %s\n", label, why)
				continue
			}
		}
		fmt.Fprintf(&head, "item i%s %s\n", im.ID, label)
		fmt.Fprintf(&body, ":i%s\n", im.ID)
		attach := assignedDisk != nil && installsToSAN(im)
		if attach && !writeDiskAttach(&body, assignedDisk, hostOnly(r.Host), a.iscsiPort(), mac) {
			fmt.Fprintln(&body, "echo Could not attach this computer's assigned iSCSI disk.")
			fmt.Fprintln(&body, "goto failed")
			continue
		}
		if attach {
			im = withSANDisk(im)
		}
		if !a.writeImageBoot(&body, im, base) {
			fmt.Fprintf(&body, "goto failed\n")
			continue
		}
		if im.Mode == "wimboot" {
			fmt.Fprintf(&capHead, "item c%s %s\n", im.ID, label)
			fmt.Fprintf(&body, ":c%s\n", im.ID)
			if !a.writeCaptureBoot(&body, im, base) {
				fmt.Fprintf(&body, "goto failed\n")
			}
		}
	}
	firstDisk := true
	for _, disk := range disks {
		if disk == nil {
			continue
		}
		label := menuClean.Replace(disk.Name) + " (iSCSI disk)"
		if firstDisk {
			head.WriteString("item --gap -- Virtual disks (iSCSI)\n")
			firstDisk = false
		}
		fmt.Fprintf(&head, "item d%s %s\n", disk.ID, label)
		fmt.Fprintf(&body, ":d%s\n", disk.ID)
		if !writeDiskBoot(&body, disk, hostOnly(r.Host), a.iscsiPort(), mac) {
			fmt.Fprintf(&body, "goto failed\n")
		}
	}
	head.WriteString("item --gap -- Tools\n")
	// The menu script is downloaded once, so a computer already sitting in the
	// menu keeps the order it was served. This entry fetches the current menu
	// from Bootbeam again without rebooting the computer.
	head.WriteString("item reloadmenu Reload menu (pick up Bootbeam changes)\n")
	if capHead.Len() > 0 {
		head.WriteString("item capture Capture a computer's disk...\n")
	}
	head.WriteString("item local Boot from this computer's disk\n")
	// While the computer waits in the menu, time out every five seconds and
	// fetch menu.ipxe again so image order and other dashboard changes appear
	// without rebooting. Any keypress restarts the five second wait.
	fmt.Fprintf(&head, "choose --default reloadmenu --timeout 5000 --retimeout 5000 target && goto ${target} || goto local\n")

	io.WriteString(w, head.String())
	io.WriteString(w, body.String())
	if capHead.Len() > 0 {
		// A sub menu: pick the Windows PE that starts capture mode.
		io.WriteString(w, ":capture\nmenu Capture a computer's disk\n")
		io.WriteString(w, "item --gap -- Starts Windows PE and waits for the Bootbeam dashboard.\n")
		io.WriteString(w, "item --gap -- Nothing on this computer is changed. Choose the Windows PE to use:\n")
		io.WriteString(w, capHead.String())
		io.WriteString(w, "item --gap --\nitem back Back to the main menu\n")
		io.WriteString(w, "choose --default back sub && goto ${sub} || goto start\n:back\ngoto start\n")
	}
	fmt.Fprintf(w, ":reloadmenu\necho Reloading the menu from Bootbeam...\nchain %s || goto start\n", menuURL)
	io.WriteString(w, ":local\nexit\n:failed\necho Boot failed. Press any key to return to the menu.\nprompt\ngoto start\n")
}

// menuLook sets the colours of the boot menu and a picture behind it. The
// official iPXE builds and ones you build yourself may lack the graphical
// console (or the firmware may not offer an 800x600 mode), so every command is
// allowed to fail and the menu then simply stays plain text.
func menuLook(base string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "console --x 800 --y 600 --picture %s/menu-bg.png --left 48 --right 48 --top 140 --bottom 50 || goto looked\n", base)
	b.WriteString("colour --rgb 0xe2e8f0 7 || goto looked\n")
	b.WriteString("colour --rgb 0x5b5bd6 4 || goto looked\n")
	b.WriteString("colour --rgb 0x38bdf8 6 || goto looked\n")
	b.WriteString("cpair --foreground 7 --background 4 1 || goto looked\n")
	b.WriteString("cpair --foreground 6 2 || goto looked\n")
	b.WriteString(":looked\n")
	return b.String()
}

func (a *App) iscsiPort() string {
	a.mu.Lock()
	addr := a.iscsiAddr
	a.mu.Unlock()
	_, port, _ := net.SplitHostPort(addr)
	return port
}

func writeDiskBoot(b *strings.Builder, disk *Disk, host, port, mac string) bool {
	uri, ok := iscsiDiskURI(disk, host, port, mac)
	if !ok {
		return false
	}
	fmt.Fprintf(b, "echo Starting %s with this computer's writable overlay ...\nsanboot %s || goto failed\n", menuClean.Replace(disk.Name), uri)
	return true
}

func writeDiskAttach(b *strings.Builder, disk *Disk, host, port, mac string) bool {
	uri, ok := iscsiDiskURI(disk, host, port, mac)
	if !ok {
		return false
	}
	fmt.Fprintf(b, "echo Attaching assigned disk %s for the installer...\nset keep-san 1\nsanhook --drive 0x80 %s || goto failed\n", menuClean.Replace(disk.Name), uri)
	return true
}

func iscsiDiskURI(disk *Disk, host, port, mac string) (string, bool) {
	if disk == nil || host == "" || port == "" {
		return "", false
	}
	for _, r := range host {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-') {
			return "", false
		}
	}
	macHex := strings.ToLower(strings.ReplaceAll(mac, ":", ""))
	if len(macHex) != 12 {
		return "", false
	}
	for _, r := range macHex {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return "", false
		}
	}
	uri := "iscsi:" + host
	if port == "3260" {
		uri += "::::"
	} else {
		uri += "::" + port + "::"
	}
	uri += iscsiOverlayTargetName(disk.ID, macHex)
	return uri, true
}

func bootableImage(im *Image) bool {
	return im != nil && (im.Mode == "linux" || im.Mode == "memdisk" || im.Mode == "sanboot" || im.Mode == "wimboot" || im.Mode == "winnt32")
}

// imageLabel is what the boot menu shows for one image.
func (a *App) imageLabel(im *Image) string {
	label := menuClean.Replace(im.Name)
	switch im.Mode {
	case "sanboot":
		if im.LoadRAM {
			label += " (loads the ISO into RAM)"
		} else {
			label += " (experimental)"
		}
	case "memdisk":
		label += " (loads the ISO into RAM)"
	case "winnt32":
		label += " (Setup through Windows PE)"
		if !a.haveIPXEFile("wimboot") {
			label += " - wimboot not downloaded yet"
		}
	case "wimboot":
		if !a.haveIPXEFile("wimboot") {
			label += " - wimboot not downloaded yet"
		}
	}
	return label
}

// writeWinPEInjects hands wimboot the files it puts into X:\Windows\System32:
// winpeshl.ini starts install.bat, install.bat connects to the install share,
// and the two helpers put the Windows PE screen in the dashboard. Both helper
// bitnesses are injected because iPXE's build architecture does not tell us
// whether Windows PE itself is 32- or 64-bit; install.bat starts the matching
// one.
func (a *App) writeWinPEInjects(b *strings.Builder, im *Image, base string) {
	fmt.Fprintf(b, "imgfetch --name winpeshl.ini %s/winpe/%s/winpeshl.ini winpeshl.ini || goto failed\n", base, im.ID)
	fmt.Fprintf(b, "imgfetch --name install.bat %s/winpe/%s/install.bat install.bat || goto failed\n", base, im.ID)
	fmt.Fprintf(b, "imgfetch --name winpeagent.exe %s/agent.exe winpeagent.exe || goto failed\n", base)
	fmt.Fprintf(b, "imgfetch --name winpeagent32.exe %s/agent.exe?arch=i386 winpeagent32.exe || goto failed\n", base)
	a.driverPlanFor(im).writeFetch(b, base)
	if im.XPDrivers && xpDriversAllowed(im) {
		// Optional: a missing bundle must not stop Windows PE from booting.
		fmt.Fprintf(b, "imgfetch --name %s %s/winpe/%s/xpd.cab %s || echo Bootbeam: could not fetch the ISO driver bundle; continuing without it\n", xpdCabName, base, im.ID, xpdCabName)
	}
}

// writeCaptureBoot starts Windows PE in capture mode: no Setup, no answer
// files, and no iSCSI disk is attached.
func (a *App) writeCaptureBoot(b *strings.Builder, im *Image, base string) bool {
	if im.Mode != "wimboot" {
		return false
	}
	fmt.Fprintf(b, "echo Loading %s in capture mode ...\n", menuClean.Replace(im.Name))
	fmt.Fprintf(b, "imgfetch %s/wimboot || goto failed\n", base)
	fmt.Fprintf(b, "imgfetch --name winpeshl.ini %s/winpe/%s/winpeshl.ini winpeshl.ini || goto failed\n", base, im.ID)
	fmt.Fprintf(b, "imgfetch --name install.bat %s/winpe/%s/install.bat?capture=1 install.bat || goto failed\n", base, im.ID)
	fmt.Fprintf(b, "imgfetch --name winpeagent.exe %s/agent.exe winpeagent.exe || goto failed\n", base)
	fmt.Fprintf(b, "imgfetch --name winpeagent32.exe %s/agent.exe?arch=i386 winpeagent32.exe || goto failed\n", base)
	a.driverPlanFor(im).writeFetch(b, base)
	writeWimFetch(b, base, im.ID, im.Wim)
	b.WriteString("imgexec wimboot || goto failed\n")
	return true
}

// writeMemdiskBoot downloads the whole ISO into RAM and starts it through
// Syslinux memdisk's CD-ROM emulation. Used for old Windows 2000/XP/2003
// images and for unrecognized images switched to Load ISO into RAM. BIOS only.
func writeMemdiskBoot(b *strings.Builder, im *Image, base, isoURL string) {
	fmt.Fprintf(b, "echo Loading the ISO into RAM (about %d MB)...\n", (im.Size+1<<20-1)>>20)
	fmt.Fprintf(b, "initrd %s || goto failed\n", isoURL)
	fmt.Fprintf(b, "chain %s/memdisk iso raw || goto failed\n", base)
}

// writeWimFetch passes the loader files of one Windows image to wimboot.
func writeWimFetch(b *strings.Builder, base, id string, wims []wimFile) {
	for _, wf := range wims {
		// The name must be set both ways: "--name" sets image->name
		// (used by the UEFI file system wimboot sees), while the trailing
		// argument sets image->cmdline, which is what iPXE uses as the
		// filename inside the CPIO archive on BIOS. With only "--name",
		// BIOS emits no CPIO headers at all and wimboot dies with "Bad
		// CPIO magic".
		fmt.Fprintf(b, "imgfetch --name %s %s/f/%s/%s %s || goto failed\n", wf.Name, base, id, wf.Path, wf.Name)
	}
}

// peSource is the Windows PE image that starts Setup for a Windows
// 2000/XP/2003 image.
type peSource struct {
	ID   string
	Name string
	Wim  []wimFile
}

// bitsWord names a Windows architecture the way the page does.
func bitsWord(arch string) string {
	if arch == "x86" {
		return "32-bit"
	}
	return "64-bit"
}

// peSourceFor picks the Windows PE that runs winnt32 for a Windows 2000/XP/2003
// image. The image can name one; otherwise the best installed Windows PE of the
// same architecture is used, because those Setup media have none.
func (a *App) peSourceFor(im *Image) (*peSource, error) {
	return a.peSourceChoice(im, im.PEImage)
}

// peRecommendedFor returns the default Windows PE for a Windows 2000/XP/2003
// image, ignoring any explicit PEImage choice.
func (a *App) peRecommendedFor(im *Image) *peSource {
	pe, err := a.peSourceChoice(im, "")
	if err != nil {
		return nil
	}
	return pe
}

func (a *App) peSourceChoice(im *Image, chosen string) (*peSource, error) {
	arch := im.Arch
	if arch == "" {
		arch = "x86"
	}
	want := bitsWord(arch)
	a.mu.Lock()
	defer a.mu.Unlock()
	var best *Image
	bestRank := -1
	for _, pe := range a.st.Images {
		if pe == nil || pe.Mode != "wimboot" || len(pe.Wim) == 0 || pe.Arch != arch {
			continue
		}
		if chosen != "" {
			if pe.ID == chosen {
				best = pe
				break
			}
			continue
		}
		if r := peRank(pe.detectedName()); r > bestRank {
			best, bestRank = pe, r
		}
	}
	if best == nil {
		if chosen != "" {
			return nil, fmt.Errorf("the Windows PE image chosen for this image is missing, or is not a %s Windows installer; add one or pick another Windows PE on this image", want)
		}
		return nil, fmt.Errorf("no %s Windows PE is installed; add a Windows Vista/7/8/8.1 installer image (a Windows 7 image is best for old hardware), which provides the Windows PE that runs Setup", want)
	}
	return &peSource{ID: best.ID, Name: best.Name, Wim: append([]wimFile(nil), best.Wim...)}, nil
}

// peRank scores a Windows installer image for running winnt32. Windows 7 PE is
// preferred for old Windows 2000/XP/2003 hardware: it still translates older
// NDIS 5.x network drivers (Windows 8 and later removed them), and the 32-bit
// version allows unsigned drivers in most cases. Windows 8/8.1 PE also runs
// winnt32; Vista PE is older still; Windows 10/11 PE is incompatible with
// winnt32, so it is only used when nothing else exists.
func peRank(name string) int {
	n := strings.ToLower(name)
	switch {
	case strings.Contains(n, "windows 7"):
		return 4
	case strings.Contains(n, "8.1") || strings.Contains(n, "windows 8"):
		return 3
	case strings.Contains(n, "vista"):
		return 2
	case strings.Contains(n, "windows 11") || strings.Contains(n, "windows 10"):
		return 1
	}
	return 0
}

// writeImageBoot writes the iPXE commands that start one image. The caller
// provides the ":failed" label; it is shared by the menu and by the direct
// boot used when somebody picks an image in the dashboard.
func (a *App) writeImageBoot(b *strings.Builder, im *Image, base string) bool {
	isoURL := base + "/iso/" + im.ID + ".iso"
	label := a.imageLabel(im)
	fmt.Fprintf(b, "echo Loading %s ...\n", label)
	switch im.Mode {
	case "wimboot":
		fmt.Fprintf(b, "imgfetch %s/wimboot || goto failed\n", base)
		if !a.smbReady(im) {
			fmt.Fprintf(b, "echo WARNING: no install share is available for %s. Windows Setup will start, but it cannot find install.wim.\n", menuClean.Replace(im.Name))
		}
		// Windows Vista and later media boot their own Windows PE, which
		// matches their sources\setup.exe and includes their iSCSI support.
		a.writeWinPEInjects(b, im, base)
		if ua := unattendedFiles(im, a.driverPlanFor(im).peDirs()); ua != nil {
			for _, name := range []string{unattendBIOS, unattendUEFI} {
				fmt.Fprintf(b, "imgfetch --name %s %s/winpe/%s/%s %s || goto failed\n", name, base, im.ID, name, name)
			}
		}
		writeWimFetch(b, base, im.ID, im.Wim)
		b.WriteString("imgexec wimboot || goto failed\n")
		return true
	case "winnt32":
		// Windows 2000/XP/2003 Setup media carry no Windows PE of their own.
		// Boot the Windows PE of another installer image here, and let
		// install.bat run this media's own winnt32.exe from the share: Setup
		// copies the files to the hard disk, so the ISO is never loaded into
		// RAM and the text-mode part needs no network at all.
		pe, err := a.peSourceFor(im)
		if err != nil {
			fmt.Fprintf(b, "echo Bootbeam: %s\n", menuClean.Replace(err.Error()))
			b.WriteString("prompt\ngoto failed\n")
			return true
		}
		fmt.Fprintf(b, "imgfetch %s/wimboot || goto failed\n", base)
		if !a.smbReady(im) {
			fmt.Fprintf(b, "echo WARNING: no install share is available for %s. Windows PE starts, but winnt32.exe cannot reach the files.\n", menuClean.Replace(im.Name))
		}
		a.writeWinPEInjects(b, im, base)
		writeWimFetch(b, base, pe.ID, pe.Wim)
		b.WriteString("imgexec wimboot || goto failed\n")
		return true
	case "sanboot":
		if im.LoadRAM {
			writeMemdiskBoot(b, im, base, isoURL)
			return true
		}
		fmt.Fprintf(b, "sanboot %s || goto failed\n", isoURL)
		return true
	case "memdisk":
		// Older Windows 2000/XP/2003 Setup images, and unrecognized images
		// switched to Load ISO into RAM: memdisk emulates the CD-ROM from the
		// whole ISO in RAM.
		writeMemdiskBoot(b, im, base, isoURL)
		return true
	case "linux":
		if im.PVE {
			a.mu.Lock()
			nfsUp := a.nfsActive
			a.mu.Unlock()
			if im.UseNFS && im.NFSArgs != "" && nfsUp {
				// The hook layer links the ISO on the NFS export to
				// /proxmox.iso, so the ISO itself is not downloaded. The
				// kernel unpacks the ISO's zstd initrd and then the layer,
				// so the much bigger gzip copy is not needed here.
				args := strings.NewReplacer(
					"{NFSHOST}", hostOnly(strings.TrimPrefix(strings.TrimPrefix(base, "http://"), "https://")),
					"{NFSEXPORT}", "/"+im.ID,
				).Replace(im.NFSArgs)
				fmt.Fprintf(b, "kernel %s/f/%s/%s %s || goto failed\n", base, im.ID, im.Kernel, args)
				for _, ir := range im.Initrds {
					fmt.Fprintf(b, "initrd %s/f/%s/%s || goto failed\n", base, im.ID, ir)
				}
				fmt.Fprintf(b, "initrd %s/hook/%s.cpio || goto failed\n", base, im.ID)
				b.WriteString("boot || goto failed\n")
				return true
			}
			// Proxmox VE mounts its own installer squashfs files from
			// /proxmox.iso inside the initramfs. The first initrd is
			// Bootbeam's gzip copy of the zstd initrd (URL ends in initrd.img
			// so iPXE gives it the name the kernel line asks for), and the
			// second carries the whole ISO as a cpio entry named proxmox.iso.
			fmt.Fprintf(b, "kernel %s/f/%s/%s %s || goto failed\n", base, im.ID, im.Kernel, im.Args)
			fmt.Fprintf(b, "initrd %s/pve/%s/initrd.img || goto failed\n", base, im.ID)
			fmt.Fprintf(b, "initrd %s proxmox.iso || goto failed\n", isoURL)
			b.WriteString("boot || goto failed\n")
			return true
		}
		useHook := im.Hook && im.HookOK && im.HookArgs != "" && !im.UseNFS
		args := im.Args
		if useHook {
			args = im.HookArgs
		}
		// Prefer reading the live system straight from the SMB share: that
		// boots a 4 GB ISO with a few hundred MB of memory instead of
		// downloading the whole ISO into RAM first.
		smbArgs := im.SMBArgs
		if smbArgs == "" && im.Kernel == casperKernel && !im.UseNFS {
			smbArgs = casperSMBArgs // images added before this existed
		}
		useSMB := false
		var share, smbUser, smbPass, smbHost string
		if smbArgs != "" && !im.Hook && !im.UseNFS {
			smbHost = hostOnly(strings.TrimPrefix(strings.TrimPrefix(base, "http://"), "https://"))
			if strings.Contains(smbHost, ":") {
				smbHost = "[" + strings.Trim(smbHost, "[]") + "]" // IPv6 in //host/share
			}
			share, smbUser, smbPass, useSMB = a.linuxSMB(im, smbHost)
		}
		if useSMB {
			args = smbArgs
		}
		// Debian-style live systems (live-boot) cannot read an SMB share at
		// all: their initrd has the NFS client but no CIFS helper. They read
		// the same ISO tree from Bootbeam's read-only NFS export instead.
		nfsHost := ""
		if im.NFSArgs != "" && (im.UseNFS || im.Kernel != casperKernel) {
			a.mu.Lock()
			nfsUp := a.nfsActive
			a.mu.Unlock()
			if nfsUp {
				args = im.NFSArgs
				nfsHost = hostOnly(strings.TrimPrefix(strings.TrimPrefix(base, "http://"), "https://"))
			}
		}
		args = strings.NewReplacer(
			"{ISO}", isoURL,
			"{FILES}", base+"/f/"+im.ID+"/",
			"{SMBHOST}", smbHost,
			"{SMBSHARE}", share,
			"{SMBUSER}", smbUser,
			"{SMBPASS}", smbPass,
			"{NFSHOST}", nfsHost,
			"{NFSEXPORT}", "/"+im.ID,
		).Replace(args)
		if im.Distro == puppyDistro && im.NoRAMCopy {
			args += " pfix=nocopy"
		}
		// The Linux remote helper is installed by the initrd hook. It runs on
		// every way of booting a casper image (SMB share, RAM copy), and also
		// on Debian-style live-boot images (NFS share or fetch= into RAM),
		// where the hook only installs the helper and leaves the boot alone.
		// Fedora Live and ArchBang have NFSArgs too, but they must not get
		// that initramfs-tools helper: Fedora's initrd is dracut, and
		// ArchBang uses its own initrd hook below.
		liveBoot := strings.HasPrefix(im.Kernel, "live/") || strings.Contains(im.Args, "boot=live")
		agentHook := false
		if (useHook || useSMB || im.UseNFS) && im.Kernel == casperKernel {
			agentHook = true
		} else if liveBoot && !im.Hook {
			agentHook = true
		}
		if agentHook {
			a.mu.Lock()
			agentKey := a.st.Config.AgentKey
			a.mu.Unlock()
			if agentKey != "" {
				extra := " bootbeam.agent=" + base + " bootbeam.agentkey=" + agentKey + " bootbeam.image=" + im.ID
				initShim := "/bootbeam-init"
				if liveBoot {
					// Debian live-boot should do its normal proc/sys/dev setup;
					// its dedicated shim only adds the live-bottom agent script.
					initShim = "/bootbeam-debian-init"
				}
				if !strings.Contains(args, "rdinit="+initShim) {
					extra += " rdinit=" + initShim
				}
				// Keep our options before "---": after it everything is an
				// argument for init rather than for the kernel/initramfs.
				if i := strings.Index(args, " ---"); i >= 0 {
					args = args[:i] + extra + args[i:]
				} else {
					args += extra
				}
			} else if !useHook && !useSMB {
				agentHook = false // nothing to install, boot exactly as before
			}
		}
		if autoArgs := linuxAutoArgs(im, base); autoArgs != "" {
			args = insertLinuxArgs(args, autoArgs)
		}
		// Everything the initrd hooks above do not cover (Fedora, Arch,
		// Manjaro, openSUSE ...) gets the helper through systemd instead.
		// MX Linux starts sysvinit by default, and Puppy has its own init.
		// The openSUSE installer has no systemd units to add, and YaST would copy
		// the extra arguments into the installed system's boot loader.
		if !agentHook && !im.ArchHook && !im.DebLoop && im.Distro != suseInstallerDistro && im.Distro != mxDistro && im.Distro != puppyDistro {
			a.mu.Lock()
			agentKey := a.st.Config.AgentKey
			a.mu.Unlock()
			args = addSystemdAgent(args, base, agentKey, im.ID)
		}
		fmt.Fprintf(b, "kernel %s/f/%s/%s %s || goto failed\n", base, im.ID, im.Kernel, args)
		for _, ir := range im.Initrds {
			fmt.Fprintf(b, "initrd %s/f/%s/%s || goto failed\n", base, im.ID, ir)
		}
		if useHook || useSMB || agentHook || im.ArchHook || im.DebLoop || im.Distro == slaxDistro || ((im.SuseNFS || im.NixLoop) && nfsHost != "") { // appended last: the kernel unpacks it after the distro's own initrd
			fmt.Fprintf(b, "initrd %s/hook/%s.cpio || goto failed\n", base, im.ID)
		}
		b.WriteString("boot || goto failed\n")
		return true
	}
	return false
}

func (a *App) haveIPXEFile(name string) bool {
	_, err := os.Stat(filepath.Join(a.dir, "ipxe", name))
	return err == nil
}

// /wimboot : the Windows loader, fetched by iPXE over HTTP.
func (a *App) hWimboot(w http.ResponseWriter, r *http.Request) {
	f, err := os.Open(filepath.Join(a.dir, "ipxe", "wimboot"))
	if err != nil {
		http.Error(w, "wimboot has not been downloaded yet (see the status chips in the web page)", http.StatusNotFound)
		return
	}
	defer f.Close()
	st, _ := f.Stat()
	http.ServeContent(w, r, "wimboot", st.ModTime(), f)
}

// /memdisk : Syslinux's BIOS CD emulator, embedded. iPXE fetches it for
// Windows 2000/XP/2003 Setup media, whose no-emulation El Torito catalog
// sanboot cannot attach. The ISO itself is loaded into RAM by iPXE.
func (a *App) hMemdisk(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(memdiskImage)
}

// /winpe/<id>/install.bat and /winpe/<id>/winpeshl.ini : generated per image and
// injected into WinPE by wimboot. They contain the SMB share that Setup should
// read install.wim from.
func (a *App) hWinPE(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/winpe/")
	i := strings.IndexByte(rest, '/')
	if i < 0 {
		http.NotFound(w, r)
		return
	}
	id, name := rest[:i], rest[i+1:]
	switch name {
	case "install.bat", "winpeshl.ini", unattendBIOS, unattendUEFI, "xpd.cab":
	default:
		http.NotFound(w, r)
		return
	}
	im, iso := a.findImage(id)
	if im == nil || (im.Mode != "wimboot" && im.Mode != "winnt32") {
		http.NotFound(w, r)
		return
	}
	if name == "xpd.cab" {
		if !im.XPDrivers || !xpDriversAllowed(im) {
			http.NotFound(w, r)
			return
		}
		bundle, err := a.xpdBundleFor(im, iso)
		if err != nil {
			http.Error(w, "cannot build the ISO driver bundle: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.ms-cab-compressed")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(bundle.Cab)
		return
	}
	var install, winpeshl string
	if r.URL.Query().Get("capture") == "1" && name == "install.bat" && im.Mode == "wimboot" {
		install, winpeshl = a.captureScript(im, hostOnly(r.Host)), winpeshlIni
	} else {
		install, winpeshl = a.winpeScripts(im, hostOnly(r.Host))
	}
	w.Header().Set("Cache-Control", "no-store")
	switch name {
	case "install.bat":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, install)
	case "winpeshl.ini":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, winpeshl)
	default:
		files := unattendedFiles(withMediaAnswers(im, iso, currentRegion()), a.driverPlanFor(im).peDirs())
		doc, ok := files[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		io.WriteString(w, doc)
	}
}

// smbReady reports whether this image has somewhere to get install.wim from.
func (a *App) smbReady(im *Image) bool {
	if strings.TrimSpace(im.Share) != "" {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	// In Windows-sharing mode the share is created on demand, when the image
	// boots.
	return a.smbActive || a.st.Config.WinSMB
}

// linuxSMB returns the share name, user and password a Linux client should
// mount to read this image's files. It returns false when the files are not
// reachable over SMB, in which case the caller falls back to HTTP.
func (a *App) linuxSMB(im *Image, host string) (share, user, pass string, ok bool) {
	if host == "" || strings.TrimSpace(im.Share) != "" {
		return "", "", "", false
	}
	a.mu.Lock()
	active, winSMB := a.smbActive, a.st.Config.WinSMB
	user, pass = a.st.Config.SMBUser, a.st.Config.SMBPass
	winUser, winPass := a.st.Config.WinSMBUser, a.st.Config.WinSMBPass
	a.mu.Unlock()
	if winSMB {
		// Windows' own file sharing: the ISO is mounted and shared read-only,
		// exactly like a Windows image.
		p, err := windowsShareSetup(a, im, host)
		if err != nil || p == "" {
			return "", "", "", false
		}
		if i := strings.LastIndexAny(p, `\/`); i >= 0 {
			p = p[i+1:]
		}
		return p, winUser, winPass, true
	}
	if active {
		return im.ID, user, pass, true
	}
	return "", "", "", false
}

// winpeScripts builds the two files wimboot injects into X:\Windows\System32.
func (a *App) winpeScripts(im *Image, host string) (string, string) {
	a.mu.Lock()
	active := a.smbActive
	winSMB := a.st.Config.WinSMB
	user, pass := a.st.Config.SMBUser, a.st.Config.SMBPass
	winUser, winPass := a.st.Config.WinSMBUser, a.st.Config.WinSMBPass
	agentKey := a.st.Config.AgentKey
	a.mu.Unlock()

	share := strings.TrimSpace(im.Share)
	external := share != ""
	var shareErr error
	switch {
	case external:
		user, pass = im.ShareUser, im.SharePass
	case winSMB && host != "":
		// Windows' own file sharing: the ISO is mounted and a read-only share
		// is created on demand.
		if p, err := windowsShareSetup(a, im, host); err == nil {
			share = p
			user, pass = winUser, winPass
		} else {
			shareErr = err
		}
	case active && host != "":
		share = `\\` + host + `\` + im.ID
	}
	share = strings.TrimRight(share, `\/`)

	var b strings.Builder
	b.WriteString("@echo off\r\n")
	b.WriteString("echo.\r\n")
	b.WriteString("echo Bootbeam: preparing Windows Setup...\r\n")
	a.driverPlanFor(im).writeBatch(&b)
	if im.XPDrivers && xpDriversAllowed(im) {
		// Unpack and load the ISO's own drivers before wpeinit starts the
		// network, so a network card Windows PE has no driver for still works.
		b.WriteString("call :loadxpd\r\n")
	}
	b.WriteString("echo Bootbeam: starting the network in the background (wpeinit)...\r\n")
	// Run wpeinit detached: on some machines it hangs for minutes, and the
	// batch must keep going and retry the connection instead of waiting.
	b.WriteString("start \"\" /b \"%SystemRoot%\\System32\\wpeinit.exe\"\r\n")
	// Start the WinPE helper first, before the share is mapped. It retries its
	// registration on its own, so the dashboard can watch and control the
	// machine even when the share connection is slow or fails.
	if base, ok := batchBaseURL(host, a.httpPort); ok {
		b.WriteString("set \"AGENT=%SystemRoot%\\System32\\winpeagent.exe\"\r\n")
		b.WriteString("if /i \"%PROCESSOR_ARCHITECTURE%\"==\"x86\" set \"AGENT=%SystemRoot%\\System32\\winpeagent32.exe\"\r\n")
		b.WriteString("if exist \"%AGENT%\" start \"\" /b \"%AGENT%\" -server " +
			base + " -key " + batValue(agentKey) + " -image " + batValue(im.ID) + " >nul 2>&1\r\n")
	}
	if share == "" {
		b.WriteString("echo.\r\n")
		b.WriteString("echo Bootbeam: no Windows install share is available.\r\n")
		switch {
		case shareErr != nil:
			b.WriteString("echo " + batValue(shareErr.Error()) + "\r\n")
		case winSMB:
			b.WriteString("echo Windows file sharing is on, but the share for this image could not be prepared.\r\n")
		default:
			b.WriteString("echo Turn on the Bootbeam server, or set an install share for this image in the web page.\r\n")
		}
		b.WriteString("echo.\r\n")
		b.WriteString("pause\r\n")
		b.WriteString("exit /b 1\r\n")
		return b.String(), winpeshlIni
	}
	b.WriteString("set \"SHARE=" + batValue(share) + "\"\r\n")
	root := uncRoot(share)
	if root != share {
		b.WriteString("set \"ROOT=" + batValue(root) + "\"\r\n")
	} else {
		b.WriteString("set \"ROOT=%SHARE%\"\r\n")
	}
	if user != "" {
		b.WriteString("set \"USER=" + batValue(user) + "\"\r\n")
	}
	// Server name, for a plain ping that needs no SMB at all.
	if srv := uncServer(share); srv != "" {
		b.WriteString("set \"SRV=" + batValue(srv) + "\"\r\n")
	}
	b.WriteString("set \"PASS=" + batValue(pass) + "\"\r\n")
	// Connect through a drive letter: Windows 7 PE is unreliable with bare
	// UNC paths (its `if exist` says "not found" on a connected share).
	rel := batValue(strings.TrimPrefix(share, root)) // "", or "\win7"
	b.WriteString("set \"DRV=Z:\"\r\n")
	b.WriteString("set \"SETUP=%DRV%" + rel + "\\setup.exe\"\r\n")
	// Wait until the network has actually come up. Windows PE's DHCP runs in
	// the background (wpeinit), and connecting during that window leaves an SMB
	// session half-open: the client waits at the tree connect for minutes and
	// then reports "net use error 2". A short stable wait avoids that.
	b.WriteString("echo Bootbeam: waiting for the network...\r\n")
	b.WriteString("set /a WAIT=0\r\n")
	b.WriteString(":waitnet\r\n")
	b.WriteString("if not defined SRV goto netready\r\n")
	b.WriteString("ping -n 1 -w 1000 %SRV% >nul 2>&1\r\n")
	b.WriteString("if not errorlevel 1 goto netready\r\n")
	b.WriteString("set /a WAIT+=1\r\n")
	b.WriteString("if %WAIT% GEQ 70 goto netready\r\n")
	b.WriteString("ping -n 2 127.0.0.1 >nul\r\n")
	b.WriteString("goto waitnet\r\n")
	b.WriteString(":netready\r\n")
	b.WriteString("net start lanmanworkstation >nul 2>&1\r\n")
	b.WriteString("ping -n 4 127.0.0.1 >nul\r\n")
	b.WriteString("set /a TRIES=0\r\n")
	b.WriteString(":connect\r\n")
	b.WriteString("set /a TRIES+=1\r\n")
	// Keep the real message in a file so the first attempts can show it.
	switch {
	case user != "" && pass != "":
		b.WriteString("net use %DRV% \"%ROOT%\" /user:\"%USER%\" \"%PASS%\" /persistent:no >\"%TEMP%\\bootbeam-netuse.txt\" 2>&1\r\n")
	case user != "":
		b.WriteString("net use %DRV% \"%ROOT%\" /user:\"%USER%\" /persistent:no >\"%TEMP%\\bootbeam-netuse.txt\" 2>&1\r\n")
	case pass != "":
		b.WriteString("net use %DRV% \"%ROOT%\" \"%PASS%\" /persistent:no >\"%TEMP%\\bootbeam-netuse.txt\" 2>&1\r\n")
	default:
		b.WriteString("net use %DRV% \"%ROOT%\" /persistent:no >\"%TEMP%\\bootbeam-netuse.txt\" 2>&1\r\n")
	}
	b.WriteString("if not errorlevel 1 goto connected\r\n")
	b.WriteString("set \"RC=%errorlevel%\"\r\n")
	b.WriteString("if \"%RC%\"==\"85\" goto nextdrive\r\n")
	b.WriteString("if \"%RC%\"==\"1326\" goto badcreds\r\n")
	b.WriteString("if \"%RC%\"==\"86\" goto badcreds\r\n")
	// Drop any half-open mapping or session from the previous attempt, so the
	// next try starts from a clean state instead of reusing a stuck connection.
	b.WriteString("net use %DRV% /delete /y >nul 2>&1\r\n")
	b.WriteString("if defined SRV net use \\\\%SRV%\\ipc$ /delete /y >nul 2>&1\r\n")
	b.WriteString("if %TRIES% EQU 1 echo Bootbeam: waiting for the network (net use error %RC%)...\r\n")
	b.WriteString("if %TRIES% LEQ 2 type \"%TEMP%\\bootbeam-netuse.txt\"\r\n")
	// WinPE on some media never loads a network card driver (Windows 7 PE
	// ships them in its driver store but wpeinit does not install them), so
	// load the common ones ourselves once the first attempts have failed.
	b.WriteString("if %TRIES% EQU 4 call :loaddrivers\r\n")
	b.WriteString("if %TRIES% EQU 12 call :diagnose\r\n")
	b.WriteString("if %TRIES% EQU 20 echo Bootbeam: still waiting... (net use error %RC%)\r\n")
	b.WriteString("if %TRIES% EQU 40 echo Bootbeam: still waiting... (net use error %RC%)\r\n")
	b.WriteString("if %TRIES% GEQ 60 goto failed\r\n")
	b.WriteString("ping -n 6 127.0.0.1 >nul\r\n")
	b.WriteString("goto connect\r\n")
	b.WriteString(":nextdrive\r\n")
	b.WriteString("echo Bootbeam: %DRV% is already used by WinPE, trying another letter.\r\n")
	b.WriteString("if \"%DRV%\"==\"Z:\" (set \"DRV=Y:\") else if \"%DRV%\"==\"Y:\" (set \"DRV=W:\") else goto failed\r\n")
	b.WriteString("set \"SETUP=%DRV%" + rel + "\\setup.exe\"\r\n")
	b.WriteString("goto connect\r\n")
	b.WriteString(":badcreds\r\n")
	b.WriteString("echo.\r\n")
	b.WriteString("echo Bootbeam: the share rejected this user name or password (net use error %RC%).\r\n")
	b.WriteString("echo Set the install share credentials again in the Bootbeam web page.\r\n")
	b.WriteString("goto failed\r\n")
	b.WriteString(":connected\r\n")
	b.WriteString("echo Connected: %ROOT% is %DRV%\r\n")
	if im.Mode == "winnt32" {
		// Windows 2000/XP/2003: the media's own winnt32.exe does the copying.
		// 32-bit media keep Setup in I386; XP x64 and Server 2003 x64 use AMD64.
		writeWinnt32Batch(&b, "%DRV%"+rel+`\`+xpdISODir(im.Arch), im.XPDrivers && xpDriversAllowed(im))
		return b.String(), winpeshlIni
	}
	// Run the WinPE Setup binary, not the media-root launcher. On Vista and
	// Windows 7 media the root setup.exe is the small autorun launcher that
	// only works from a running Windows; the real Windows PE setup engine is
	// sources\setup.exe. Launching the root one in WinPE crashes with
	// STATUS_ARRAY_BOUNDS_EXCEEDED (0xC000008C). Keep the root path as a
	// fallback for unusual media.
	b.WriteString("if exist \"%DRV%" + rel + "\\sources\\setup.exe\" set \"SETUP=%DRV%" + rel + "\\sources\\setup.exe\"\r\n")
	if im.BypassChecks && isWindows11(im) {
		writeBypassChecks(&b)
	}
	// Use the answer files Bootbeam generated for this image, when it did.
	// BIOS and UEFI need different partition layouts, so ask WinPE which
	// firmware is running and pick the matching file.
	b.WriteString("set \"UNATTEND=\"\r\n")
	b.WriteString("set \"FW=1\"\r\n")
	b.WriteString("for /f \"tokens=3\" %%A in ('reg query \"HKLM\\SYSTEM\\CurrentControlSet\\Control\" /v PEFirmwareType 2^>nul') do set \"FW=%%A\"\r\n")
	b.WriteString("if /i \"%FW%\"==\"0x2\" goto firmwareuefi\r\n")
	b.WriteString("if exist \"%SystemRoot%\\System32\\" + unattendBIOS + "\" set \"UNATTEND=%SystemRoot%\\System32\\" + unattendBIOS + "\"\r\n")
	b.WriteString("goto firmwaredone\r\n")
	b.WriteString(":firmwareuefi\r\n")
	b.WriteString("if exist \"%SystemRoot%\\System32\\" + unattendUEFI + "\" set \"UNATTEND=%SystemRoot%\\System32\\" + unattendUEFI + "\"\r\n")
	b.WriteString(":firmwaredone\r\n")
	b.WriteString("if not defined UNATTEND goto runsetup\r\n")
	b.WriteString("echo Bootbeam: starting Setup with the answer file from Bootbeam.\r\n")
	b.WriteString("\"%SETUP%\" /unattend:\"%UNATTEND%\"\r\n")
	b.WriteString("if errorlevel 1 goto unattendfailed\r\n")
	b.WriteString("goto done\r\n")
	b.WriteString(":unattendfailed\r\n")
	b.WriteString("echo Bootbeam: Windows Setup refused the answer file, continuing with the normal screens.\r\n")
	b.WriteString(":runsetup\r\n")
	b.WriteString("\"%SETUP%\"\r\n")
	b.WriteString("if errorlevel 1 goto failed\r\n")
	b.WriteString("goto done\r\n")
	// Not called by falling through: loaddrivers and diagnose are only
	// reached with `call`.
	writeWinPEDiagnose(&b)
	b.WriteString(":failed\r\n")
	b.WriteString("echo.\r\n")
	b.WriteString("echo Bootbeam: could not start Windows Setup from %SETUP%.\r\n")
	b.WriteString("echo Check that Bootbeam is still running, the network cable is connected, and the share allows this user.\r\n")
	b.WriteString("echo.\r\n")
	b.WriteString("echo --- last net use message ---\r\n")
	b.WriteString("type \"%TEMP%\\bootbeam-netuse.txt\"\r\n")
	b.WriteString("call :diagnose\r\n")
	b.WriteString("pause\r\n")
	b.WriteString(":done\r\n")
	return b.String(), winpeshlIni
}

const winpeshlIni = "[LaunchApps]\r\n\"install.bat\"\r\n"

// writeWinPELoadDrivers writes the :loaddrivers subroutine for install.bat.
// After the first connection attempts fail, load the network and storage
// drivers Windows PE ships in its DriverStore but does not start on its own.
// The loop discovers INFs by class instead of hard-coding x64 file names, so it
// works for 32-bit and 64-bit PE and finds each driver's actual folder name.
// System is a broad class: it holds the server network drivers netbvbda.inf and
// netevbda.inf, but also base system INFs (acpi.inf, machine.inf and others),
// so only net*.inf files from System are loaded.
func writeWinPELoadDrivers(b *strings.Builder) {
	b.WriteString(":loaddrivers\r\n")
	b.WriteString("echo.\r\n")
	b.WriteString("echo Bootbeam: loading network and storage drivers from the WinPE driver store...\r\n")
	b.WriteString("for /r \"%SystemRoot%\\System32\\DriverStore\\FileRepository\" %%F in (*.inf) do call :loaddriver \"%%F\"\r\n")
	b.WriteString("net start dhcp >nul 2>&1\r\n")
	b.WriteString("ipconfig /renew >nul 2>&1\r\n")
	b.WriteString("exit /b 0\r\n")
	b.WriteString(":loaddriver\r\n")
	b.WriteString("set \"BB_INF=%~1\"\r\n")
	b.WriteString("set \"BB_NAME=%~nx1\"\r\n")
	b.WriteString("set \"BB_CLASS=\"\r\n")
	// INF files write the class both as "Class = Net" and "Class=Net".
	// The tab must come before the space in delims; with " <tab>" cmd drops
	// the space delimiter and "Class = Net" is not recognised.
	b.WriteString("for /f \"usebackq tokens=1,2 delims==\t \" %%A in (\"%BB_INF%\") do if not defined BB_CLASS if /i \"%%A\"==\"Class\" set \"BB_CLASS=%%B\"\r\n")
	b.WriteString("if /i \"%BB_CLASS%\"==\"Net\" drvload \"%BB_INF%\" >nul 2>&1\r\n")
	b.WriteString("if /i \"%BB_CLASS%\"==\"SCSIAdapter\" drvload \"%BB_INF%\" >nul 2>&1\r\n")
	b.WriteString("if /i \"%BB_CLASS%\"==\"HDC\" drvload \"%BB_INF%\" >nul 2>&1\r\n")
	b.WriteString("if /i not \"%BB_CLASS%\"==\"System\" exit /b 0\r\n")
	b.WriteString("if /i not \"%BB_NAME:~0,3%\"==\"net\" exit /b 0\r\n")
	b.WriteString("drvload \"%BB_INF%\" >nul 2>&1\r\n")
	b.WriteString("exit /b 0\r\n")
}

// writeXPDriverLoader writes the :loadxpd subroutine for install.bat of a
// Windows 2000/XP/2003 image when the image's "ISO's own drivers" option is
// on. Bootbeam builds one uncompressed cabinet of the ISO's network and
// storage INFs and their SYS files on the server and wimboot injects it into
// Windows PE before Windows PE starts. install.bat calls this before wpeinit,
// so Windows PE gets those drivers even when its own driver store has no
// working network driver and the network is not up yet. Windows PE's own
// expand.exe unpacks the cabinet into the PE RAM disk, then drvload tries each
// INF. The files stay in Windows PE only; nothing is added to the XP/2003
// files that winnt32 copies to the disk. 32-bit media use a 32-bit PE and
// I386 drivers; 64-bit media use a 64-bit PE and AMD64 drivers (which still
// must be signed for 64-bit Windows PE to accept them).
func writeXPDriverLoader(b *strings.Builder) {
	b.WriteString(":loadxpd\r\n")
	b.WriteString("if /i not \"%PROCESSOR_ARCHITECTURE%\"==\"x86\" if /i not \"%PROCESSOR_ARCHITECTURE%\"==\"AMD64\" exit /b 0\r\n")
	b.WriteString("set \"BB_XPD=X:\\bootbeam-xpd\"\r\n")
	b.WriteString("set \"BB_XPDCAB=%SystemRoot%\\System32\\" + xpdCabName + "\"\r\n")
	b.WriteString("if not exist \"%BB_XPDCAB%\" exit /b 0\r\n")
	b.WriteString("echo Bootbeam: loading the network and storage drivers from this ISO into Windows PE...\r\n")
	b.WriteString("if exist \"%BB_XPD%\" rd /s /q \"%BB_XPD%\" >nul 2>&1\r\n")
	b.WriteString("mkdir \"%BB_XPD%\" >nul 2>&1\r\n")
	// No trailing backslash on the destination: in a batch file "\"%VAR%\\\""
	// passes a literal quote to expand.exe's argument parser, which then fails
	// to open the output directory. -F:* is required for a multi-file cabinet.
	b.WriteString("expand \"%BB_XPDCAB%\" -F:* \"%BB_XPD%\" >nul 2>&1\r\n")
	b.WriteString("del \"%BB_XPDCAB%\" >nul 2>&1\r\n")
	b.WriteString("if not exist \"%BB_XPD%\\*.inf\" exit /b 0\r\n")
	b.WriteString("for %%F in (\"%BB_XPD%\\*.inf\") do call :loadxpdinf \"%%~F\"\r\n")
	b.WriteString("exit /b 0\r\n")
	b.WriteString(":loadxpdinf\r\n")
	b.WriteString("if not exist \"%~1\" exit /b 0\r\n")
	b.WriteString("set \"BB_XINF=%~1\"\r\n")
	b.WriteString("set \"BB_XCLASS=\"\r\n")
	b.WriteString("for /f \"usebackq tokens=1,2 delims==\t \" %%A in (\"%BB_XINF%\") do if not defined BB_XCLASS if /i \"%%A\"==\"Class\" set \"BB_XCLASS=%%B\"\r\n")
	b.WriteString("if /i not \"%BB_XCLASS%\"==\"Net\" if /i not \"%BB_XCLASS%\"==\"SCSIAdapter\" if /i not \"%BB_XCLASS%\"==\"HDC\" exit /b 0\r\n")
	b.WriteString("drvload \"%BB_XINF%\" >nul 2>&1\r\n")
	b.WriteString("exit /b 0\r\n")
}

// writeWinPEDiagnose writes the two subroutines install.bat calls with `call`
// while it waits for the network: loading the network and storage drivers
// Windows PE ships but does not install, and printing what the network is doing.
func writeWinPEDiagnose(b *strings.Builder) {
	writeWinPELoadDrivers(b)
	b.WriteString(":diagnose\r\n")
	b.WriteString("echo.\r\n")
	b.WriteString("echo --- Bootbeam: network diagnose ---\r\n")
	b.WriteString("net start\r\n")
	b.WriteString("echo --- wpeinit log ---\r\n")
	b.WriteString("type \"%SystemRoot%\\System32\\wpeinit.log\"\r\n")
	b.WriteString("echo --- ipconfig /all ---\r\n")
	b.WriteString("ipconfig /all\r\n")
	b.WriteString("echo --- ping the server ---\r\n")
	b.WriteString("ping -n 2 %SRV%\r\n")
	b.WriteString("echo -----------------------------------\r\n")
	b.WriteString("exit /b 0\r\n")
}

// xpDriversAllowed reports whether the image can use its ISO's own XP/2003
// drivers in Windows PE: 32-bit and 64-bit Windows 2000/XP/2003 (winnt32)
// media. The bundle is built from the matching I386 or AMD64 Setup folder, so
// the drivers match the PE that runs winnt32. 64-bit Windows PE still rejects
// unsigned 64-bit kernel drivers, just like drivers added on the Drivers page.
func xpDriversAllowed(im *Image) bool {
	if im == nil || im.Mode != "winnt32" {
		return false
	}
	return im.Arch == "" || im.Arch == "x86" || im.Arch == "amd64"
}

// writeWinnt32Batch writes the part of install.bat that installs Windows
// 2000/XP/2003. Their Setup has no Windows PE, and its setup.exe wants a
// bootable CD with a no-emulation El Torito catalog that network boot cannot
// provide. The media's own winnt32.exe does the same job from inside Windows
// PE, exactly as it does when XP is installed from a USB stick: it prepares the
// first disk, copies $WIN_NT$.~BT and the Setup tree (I386 or AMD64) to it and
// makes it bootable. Text-mode Setup then runs from the disk, so neither the
// ISO nor the running system is read over the network. src is a batch
// expression such as %DRV%\i386 or %DRV%\amd64. xpDrivers adds the :loadxpd
// subroutine that unpacks the ISO's own network and storage drivers into
// Windows PE only; install.bat calls it before wpeinit, when the fetch
// injected the cabinet before Windows PE starts.
func writeWinnt32Batch(b *strings.Builder, src string, xpDrivers bool) {
	line := func(s string) { b.WriteString(s + "\r\n") }
	line(`set "SRC=` + src + `"`)
	line(`if not exist "%SRC%\winnt32.exe" goto nosource`)
	// Never copy twice. Once winnt32 has prepared the disk, the next boot must
	// run text-mode Setup from it; without this check a remembered computer
	// would start Windows PE and copy everything again on every reboot.
	line(`if exist "C:\WINDOWS\system32\config\SYSTEM" goto alreadyinstalled`)
	line(`if exist "C:\$WIN_NT$.~BT\setupldr.bin" goto resume`)
	line(`echo Bootbeam: preparing the first hard disk for Windows Setup...`)
	line(`echo Bootbeam: everything on disk 0 is erased.`)
	line(`set "DP=%TEMP%\bootbeam-disk.txt"`)
	line(`>"%DP%" echo select disk 0`)
	line(`>>"%DP%" echo clean`)
	line(`>>"%DP%" echo create partition primary`)
	line(`>>"%DP%" echo format fs=ntfs quick`)
	line(`>>"%DP%" echo active`)
	line(`>>"%DP%" echo assign letter=C`)
	line(`diskpart /s "%DP%" >"%TEMP%\bootbeam-diskpart.txt" 2>&1`)
	line(`if not exist C:\ goto diskfailed`)
	line(`echo Bootbeam: copying the Setup files to C: (this takes a few minutes)...`)
	line(`cd /d "%SRC%"`)
	// /makelocalsource copies the Setup tree, so the text-mode part needs no
	// network. /noreboot keeps control: the message below must be visible, and
	// this batch restarts the computer itself.
	line(`winnt32.exe /syspart:C: /tempdrive:C: /makelocalsource /noreboot`)
	line(`if errorlevel 1 goto winnt32failed`)
	line(`:resume`)
	line(`echo Bootbeam: restarting to continue Windows Setup from the hard disk...`)
	line(`ping -n 6 127.0.0.1 >nul`)
	line(`wpeutil reboot`)
	line(`goto done`)
	line(`:alreadyinstalled`)
	line(`echo Bootbeam: the first hard disk already has Windows on it, so nothing was copied.`)
	line(`echo Wipe that disk first if you really want to install Windows again.`)
	line(`pause`)
	line(`goto done`)
	line(`:nosource`)
	line(`echo Bootbeam: %SRC% has no winnt32.exe, so this is not Windows 2000/XP/2003 Setup media.`)
	line(`goto failed`)
	line(`:diskfailed`)
	line(`echo Bootbeam: disk 0 could not be prepared for Windows Setup.`)
	line(`type "%TEMP%\bootbeam-diskpart.txt"`)
	line(`goto failed`)
	line(`:winnt32failed`)
	line(`echo Bootbeam: winnt32.exe could not copy the Setup files to disk 0.`)
	line(`goto failed`)
	writeWinPEDiagnose(b)
	if xpDrivers {
		writeXPDriverLoader(b)
	}
	line(`:failed`)
	line(`echo.`)
	line(`echo Bootbeam: could not start Windows Setup from %SRC%.`)
	line(`echo Check that Bootbeam is still running, the network cable is connected, and the share allows this user.`)
	line(`echo.`)
	line(`echo --- last net use message ---`)
	line(`type "%TEMP%\bootbeam-netuse.txt"`)
	line(`call :diagnose`)
	line(`pause`)
	line(`:done`)
}

// batValue escapes a value for `set "NAME=value"`. Percent signs would be
// expanded when the line runs, and CR/LF would break the file.
func batValue(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	s = strings.ReplaceAll(s, "%", "%%")
	return s
}

// batchBaseURL builds the http://host:port the WinPE helper should talk to.
// Only plain host names and IPv4 addresses are accepted, so nothing from the
// request can add lines to install.bat.
func batchBaseURL(host, port string) (string, bool) {
	h := strings.TrimSpace(host)
	if h == "" {
		return "", false
	}
	for _, r := range h {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-'
		if !ok {
			return "", false
		}
	}
	p := strings.TrimPrefix(strings.TrimSpace(port), ":")
	if p == "" {
		return "http://" + h, true
	}
	for _, r := range p {
		if r < '0' || r > '9' {
			return "", false
		}
	}
	return "http://" + h + ":" + p, true
}

// uncServer returns the server part of a UNC path: \\server\share\x -> server.
func uncServer(p string) string {
	rest := strings.TrimPrefix(p, `\\`)
	if i := strings.IndexAny(rest, `\/`); i >= 0 {
		return rest[:i]
	}
	return rest
}

// uncRoot drops a subdirectory from a UNC path: \\server\share\win7 becomes
// \\server\share, which is what `net use` expects.
func uncRoot(p string) string {
	rest := strings.TrimPrefix(p, `\\`)
	parts := strings.SplitN(rest, `\`, 3)
	if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
		return `\\` + parts[0] + `\` + parts[1]
	}
	return p
}

// hostOnly drops the port from an HTTP Host header (and IPv6 brackets).
func hostOnly(h string) string {
	if strings.HasPrefix(h, "[") {
		if i := strings.IndexByte(h, ']'); i > 0 {
			return h[1:i]
		}
	}
	if strings.Count(h, ":") == 1 {
		if i := strings.LastIndexByte(h, ':'); i > 0 {
			return h[:i]
		}
	}
	return h
}

// findImage returns the image and its (lazily opened) ISO reader.
func (a *App) findImage(id string) (*Image, *isoFS) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, im := range a.st.Images {
		if im.ID != id {
			continue
		}
		if iso, ok := a.isos[id]; ok {
			return im, iso
		}
		iso, err := openISO(im.Path)
		if err != nil {
			return im, nil
		}
		a.isos[id] = iso
		return im, iso
	}
	return nil, nil
}

func (a *App) noteHTTP(r *http.Request, im *Image, status string) {
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	a.touch(ip, "", "", status, im.Name)
}

// /iso/<id>.iso : the whole ISO (supports Range requests).
func (a *App) hISO(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/iso/"), ".iso")
	im, _ := a.findImage(id)
	if im == nil || im.Folder {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(im.Path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	a.noteHTTP(r, im, "Downloading the ISO")
	http.ServeContent(w, r, im.ID+".iso", st.ModTime(), f)
}

// /pve/<id>/initrd.img : the Proxmox VE installer initrd, decompressed from
// zstd and recompressed as gzip so iPXE can combine it with the named
// proxmox.iso initrd.
func (a *App) hPVEInitrd(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/pve/")
	id, name, ok := strings.Cut(rest, "/")
	if !ok || name != "initrd.img" {
		http.NotFound(w, r)
		return
	}
	im, iso := a.findImage(id)
	if im == nil || iso == nil || !im.PVE || im.Folder {
		http.NotFound(w, r)
		return
	}
	p := "boot/initrd.img"
	if len(im.Initrds) > 0 {
		p = im.Initrds[0]
	}
	e, ok := iso.lookup(p)
	if !ok || e.dir {
		http.NotFound(w, r)
		return
	}
	rd, err := iso.reader(e)
	if err != nil {
		http.Error(w, "cannot read the installer initrd: "+err.Error(), http.StatusInternalServerError)
		return
	}
	var head [4]byte
	n, _ := rd.ReadAt(head[:], 0)
	a.noteHTTP(r, im, "Loading the installer initrd")
	if n < 4 || head != [4]byte{0x28, 0xb5, 0x2f, 0xfd} {
		http.ServeContent(w, r, "initrd.img", time.Time{}, rd)
		return
	}
	f, err := a.pveInitrdFile(im, iso, rd)
	if err != nil {
		log.Printf("Proxmox initrd for %s: %v", im.Name, err)
		http.Error(w, "cannot convert the installer initrd: "+err.Error(), http.StatusInternalServerError)
		return
	}
	defer f.Close()
	// ServeContent sends a Content-Length. iPXE needs it: without one it
	// enlarges its buffer for every chunk, which takes minutes at this size.
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "", time.Time{}, f)
}

// pveInitrdFile opens the gzip copy of a zstd compressed Proxmox VE initrd,
// making it on first use. Copies are kept in <data>/cache.
func (a *App) pveInitrdFile(im *Image, iso *isoFS, rd io.Reader) (*os.File, error) {
	a.pveMu.Lock()
	defer a.pveMu.Unlock()
	dir := filepath.Join(a.dir, "cache")
	name := filepath.Join(dir, fmt.Sprintf("pve-%s-%d-%d.img", im.ID, iso.size, iso.modTime.Unix()))
	if f, err := os.Open(name); err == nil {
		return f, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	a.dropPVEInitrds(im.ID) // copies made from an older ISO file
	tmp, err := os.CreateTemp(dir, "pve-"+im.ID+"-*.tmp")
	if err != nil {
		return nil, err
	}
	err = zstdToGzip(tmp, rd)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), name)
	}
	if err != nil {
		os.Remove(tmp.Name())
		return nil, err
	}
	return os.Open(name)
}

// dropPVEInitrds removes the converted initrds of one image.
func (a *App) dropPVEInitrds(id string) {
	old, _ := filepath.Glob(filepath.Join(a.dir, "cache", "pve-"+id+"-*"))
	for _, p := range old {
		os.Remove(p)
	}
}

func zstdToGzip(w io.Writer, r io.Reader) error {
	zr, err := zstd.NewReader(r)
	if err != nil {
		return err
	}
	defer zr.Close()
	gz, err := gzip.NewWriterLevel(w, gzip.BestSpeed)
	if err != nil {
		return err
	}
	if _, err := io.Copy(gz, zr); err != nil {
		return err
	}
	return gz.Close()
}

// /f/<id>/<path inside the ISO> : a single file taken out of the ISO.
func (a *App) hFile(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/f/")
	i := strings.IndexByte(rest, '/')
	if i < 0 {
		http.NotFound(w, r)
		return
	}
	im, iso := a.findImage(rest[:i])
	if im == nil || iso == nil {
		http.NotFound(w, r)
		return
	}
	p := rest[i+1:]
	e, ok := iso.lookup(p)
	if !ok || e.dir {
		http.NotFound(w, r)
		return
	}
	rd, err := iso.reader(e)
	if err != nil {
		http.Error(w, "cannot read this file inside the image: "+err.Error(), http.StatusInternalServerError)
		return
	}
	switch {
	case p == im.Kernel:
		a.noteHTTP(r, im, "Booting")
	case strings.HasSuffix(strings.ToLower(p), ".squashfs"), strings.HasSuffix(strings.ToLower(p), ".sfs"):
		a.noteHTTP(r, im, "Loading the system image")
	case strings.HasSuffix(strings.ToLower(p), ".wim"):
		a.noteHTTP(r, im, "Loading Windows PE")
	}
	http.ServeContent(w, r, filepath.Base(p), time.Time{}, rd)
}
