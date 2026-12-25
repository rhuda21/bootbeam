package main

// Live status for the services Bootbeam runs.
//
// The dashboard used to show a handful of booleans: "Boot (DHCP + TFTP)", HTTP,
// SMB, NFS and iSCSI, each either on or off. That hid what actually happened
// (the iPXE loader going out over TFTP, a Windows PE image read over HTTP, a
// live system reading pieces of its squashfs over NFS) and it merged DHCP and
// TFTP, so a failure in one looked like a failure of both.
//
// Each service now has a meter that counts what it served and remembers the
// latest client and file. The meters are updated from the hot paths (one short
// lock per block or read) and read by /api/status once per poll. The numbers
// describe the current server run: they reset when the service starts, because
// "since the server was turned on" is what an operator wants to see.

import (
	"fmt"
	"net"
	"strings"
	"sync"
	"time"
)

// svcMeter counts the work of one service. Active is what is in flight right
// now (a transfer, a request being answered), Sessions is open connections.
type svcMeter struct {
	Requests int64     `json:"requests"`
	Errors   int64     `json:"errors"`
	Bytes    int64     `json:"bytes"`
	Active   int       `json:"active"`
	Sessions int       `json:"sessions"`
	Since    time.Time `json:"since,omitempty"`
	Last     time.Time `json:"last,omitempty"`
	Client   string    `json:"client,omitempty"`
	File     string    `json:"file,omitempty"`
	LastErr  string    `json:"lastError,omitempty"`
}

// svcMeters holds one meter per service, keyed by its id (dhcp, tftp, http,
// smb, nfs, iscsi, agent).
type svcMeters struct {
	mu sync.Mutex
	m  map[string]*svcMeter
}

func (s *svcMeters) get(name string) *svcMeter {
	if s.m == nil {
		s.m = map[string]*svcMeter{}
	}
	m := s.m[name]
	if m == nil {
		m = &svcMeter{Since: time.Now()}
		s.m[name] = m
	}
	return m
}

// snapshot copies a meter so the page never reads a struct while it changes.
func (s *svcMeters) snapshot(name string) svcMeter {
	s.mu.Lock()
	defer s.mu.Unlock()
	return *s.get(name)
}

// svcReset starts a new measurement window, for example when a listener binds.
func (a *App) svcReset(name string) {
	a.svc.mu.Lock()
	if a.svc.m == nil {
		a.svc.m = map[string]*svcMeter{}
	}
	a.svc.m[name] = &svcMeter{Since: time.Now()}
	a.svc.mu.Unlock()
}

// svcRequest counts one completed request and remembers who asked for what.
func (a *App) svcRequest(name, client, file string) {
	a.svc.mu.Lock()
	m := a.svc.get(name)
	m.Requests++
	m.Last = time.Now()
	if client != "" {
		m.Client = client
	}
	if file != "" {
		m.File = file
	}
	a.svc.mu.Unlock()
}

// svcBegin counts a request or transfer that is starting right now.
func (a *App) svcBegin(name, client, file string) {
	a.svc.mu.Lock()
	m := a.svc.get(name)
	m.Requests++
	m.Active++
	m.Last = time.Now()
	if client != "" {
		m.Client = client
	}
	if file != "" {
		m.File = file
	}
	a.svc.mu.Unlock()
}

// svcEnd marks the request/transfer started with svcBegin as finished.
func (a *App) svcEnd(name string) {
	a.svc.mu.Lock()
	m := a.svc.get(name)
	if m.Active > 0 {
		m.Active--
	}
	m.Last = time.Now()
	a.svc.mu.Unlock()
}

// svcBytes adds traffic to a service. Called for every block or read, so it
// only takes the meter lock and does no allocation.
func (a *App) svcBytes(name string, n int64) {
	if n <= 0 {
		return
	}
	a.svc.mu.Lock()
	m := a.svc.get(name)
	m.Bytes += n
	m.Last = time.Now()
	a.svc.mu.Unlock()
}

// svcNote records the latest client/file without counting a new request, for
// protocols where one call already counted the request (an NFS READ).
func (a *App) svcNote(name, client, file string) {
	a.svc.mu.Lock()
	m := a.svc.get(name)
	m.Last = time.Now()
	if client != "" {
		m.Client = client
	}
	if file != "" {
		m.File = file
	}
	a.svc.mu.Unlock()
}

// svcError records a failed request or transfer and keeps its message.
func (a *App) svcError(name, client, file, msg string) {
	a.svc.mu.Lock()
	m := a.svc.get(name)
	m.Errors++
	m.Last = time.Now()
	if client != "" {
		m.Client = client
	}
	if file != "" {
		m.File = file
	}
	if msg != "" {
		m.LastErr = msg
	}
	a.svc.mu.Unlock()
}

// svcSession tracks open connections (SMB, NFS, iSCSI).
func (a *App) svcSession(name string, delta int) {
	a.svc.mu.Lock()
	m := a.svc.get(name)
	m.Sessions += delta
	if m.Sessions < 0 {
		m.Sessions = 0
	}
	m.Last = time.Now()
	a.svc.mu.Unlock()
}

// svcView is one row of the Status page and one tile in the Overview services
// card. State is "on", "idle", "off", "disabled" or "error".
type svcView struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	State   string   `json:"state"`
	Addrs   []string `json:"addrs,omitempty"`
	Summary string   `json:"summary,omitempty"`
	Detail  string   `json:"detail,omitempty"`
	Stats   svcMeter `json:"stats"`
}

// listenText turns ":445" into "port 445 on all connections" and
// "192.168.1.5:445" into that address. A service that binds 0.0.0.0 answers on
// every network connection, which is worth saying out loud on the status page.
func listenText(addr, defPort string) string {
	if addr == "" || addr == "off" {
		return ""
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if port == "" {
		port = defPort
	}
	if host == "" {
		return "port " + port + " on all connections"
	}
	return net.JoinHostPort(host, port)
}

func serviceBootView(id, name, port, extraPort, summary string, running bool, bootIPs, bootFails []string, stats svcMeter) svcView {
	v := svcView{ID: id, Name: name, Summary: summary, Stats: stats}
	switch {
	case !running:
		v.State = "off"
		v.Detail = "The network boot server is off."
	case len(bootIPs) == 0:
		v.State = "error"
		v.Detail = firstText(bootFails)
		if v.Detail == "" {
			v.Detail = "No connection could be started."
		}
	default:
		v.State = "on"
		for _, ip := range bootIPs {
			if port != "" {
				v.Addrs = append(v.Addrs, net.JoinHostPort(ip, port))
			}
			if extraPort != "" {
				v.Addrs = append(v.Addrs, net.JoinHostPort(ip, extraPort))
			}
		}
		if len(bootFails) > 0 {
			v.Detail = firstText(bootFails)
		}
	}
	return v
}

func firstText(list []string) string {
	for _, s := range list {
		if s = strings.TrimSpace(s); s != "" {
			return s
		}
	}
	return ""
}

// serviceViews reports every service with its real listening state and its
// live counters. This is the only place that decides whether something is
// "on", "idle" (nothing needs it), "off" (server stopped) or "error" (it was
// needed but did not start), so the dashboard and the status page agree.
func (a *App) serviceViews() []svcView {
	a.mu.Lock()
	running := a.running
	bootIPs := append([]string(nil), a.bootIPs...)
	bootFails := append([]string(nil), a.bootFails...)
	smbActive, smbPortBusy := a.smbActive, a.smbPortBusy
	smbAddr := a.smbAddr
	winSMB := a.st.Config.WinSMB
	dhcpMode := a.st.Config.DHCPMode
	nfsActive := a.nfsActive
	nfsAddr, nfsMountAddr, nfsPmapAddr := a.nfsAddr, a.nfsMountAddr, a.nfsPmapAddr
	iscsiActive := a.iscsiActive
	iscsiAddr := a.iscsiAddr
	httpAddr, httpPort := a.httpAddr, a.httpPort
	serverErr := a.lastErr
	agents := 0
	var agentLast time.Time
	for _, c := range a.agents {
		if c != nil && time.Since(c.last) < 20*time.Second {
			agents++
			if c.last.After(agentLast) {
				agentLast = c.last
			}
		}
	}
	a.mu.Unlock()

	// These take a.mu themselves, so they run after the snapshot above.
	needSMB := a.wantBuiltinSMB()
	needNFS := a.wantBuiltinNFS()
	targets := len(a.iscsiTargets())
	ifaces := a.selectedIfaces()

	out := make([]svcView, 0, 7)

	dhcpName, dhcpSummary := "DHCP proxy", "Tells PXE firmware which boot file to load; your router still gives out the IP addresses."
	if dhcpMode == dhcpModeServer {
		dhcpName = "DHCP server"
		dhcpSummary = "Leases IPv4 addresses from each selected interface's subnet and supplies PXE boot details. Disable other DHCP servers on these networks."
	}
	out = append(out, serviceBootView("dhcp", dhcpName, "67", "4011",
		dhcpSummary,
		running, bootIPs, bootFails, a.svc.snapshot("dhcp")))

	out = append(out, serviceBootView("tftp", "TFTP", "69", "",
		"Sends the small iPXE loader; everything after that is read over HTTP.",
		running, bootIPs, bootFails, a.svc.snapshot("tftp")))

	httpView := svcView{ID: "http", Name: "HTTP", State: "on",
		Summary: "Serves the boot menu, files inside ISOs, ISO byte ranges for Debian installer NBD network disks, Windows PE files and this page.",
		Detail:  "Always on while Bootbeam runs. Boot files are open on the boot network; the dashboard API needs the access token.",
		Stats:   a.svc.snapshot("http")}
	if text := listenText(httpAddr, httpPort); text != "" {
		httpView.Addrs = []string{text}
	}
	out = append(out, httpView)

	smbView := svcView{ID: "smb", Name: "SMB", Stats: a.svc.snapshot("smb")}
	switch {
	case winSMB:
		smbView.State = "on"
		smbView.Addrs = []string{"Windows file sharing, port 445"}
		smbView.Summary = "Windows shares each image read-only; Bootbeam creates and removes the shares."
	case smbActive:
		smbView.State = "on"
		smbView.Summary = "Computers read install files from the image share, read-only."
		if text := listenText(smbAddr, "445"); text != "" {
			smbView.Addrs = []string{text}
		}
	case smbAddr == "off":
		smbView.State = "disabled"
		smbView.Detail = "Turned off with -smb off."
	case !running:
		smbView.State = "off"
		smbView.Detail = "The network boot server is off."
	case smbPortBusy:
		smbView.State = "error"
		smbView.Detail = "Port 445 is used by this computer's own file sharing. Use Free port 445, or switch the image to Windows file sharing mode."
	case !needSMB:
		smbView.State = "idle"
		smbView.Detail = "No image needs a Windows install share right now."
	default:
		smbView.State = "error"
		smbView.Detail = lastErrText(smbView.Stats, "It did not start. See the SMB page.")
	}
	out = append(out, smbView)

	nfsView := svcView{ID: "nfs", Name: "NFS", Stats: a.svc.snapshot("nfs")}
	switch {
	case nfsAddr == "off":
		nfsView.State = "disabled"
		nfsView.Detail = "Turned off with -nfs off."
	case nfsActive:
		nfsView.State = "on"
		nfsView.Summary = "Debian-style live images read their system files from here instead of loading the ISO into RAM."
		for _, addr := range []struct{ addr, def string }{
			{nfsAddr, "2049"}, {nfsMountAddr, "20048"}, {nfsPmapAddr, "111"},
		} {
			if text := listenText(addr.addr, addr.def); text != "" {
				nfsView.Addrs = append(nfsView.Addrs, text)
			}
		}
	case !running:
		nfsView.State = "off"
		nfsView.Detail = "The network boot server is off."
	case !needNFS:
		nfsView.State = "idle"
		nfsView.Detail = "No image needs the NFS export. Debian live-boot images use it automatically."
	default:
		nfsView.State = "error"
		nfsView.Detail = lastErrText(nfsView.Stats, "It did not start. Ports 111, 2049 or 20048 may be taken.")
	}
	out = append(out, nfsView)

	iscsiView := svcView{ID: "iscsi", Name: "iSCSI", Stats: a.svc.snapshot("iscsi")}
	switch {
	case iscsiAddr == "off":
		iscsiView.State = "disabled"
		iscsiView.Detail = "Turned off with -iscsi off."
	case iscsiActive:
		iscsiView.State = "on"
		iscsiView.Summary = fmt.Sprintf("%d ISO/VHD target(s) for SAN boot, read-only unless a client overlay exists.", targets)
		if _, port, err := net.SplitHostPort(iscsiAddr); err == nil {
			for _, ifc := range ifaces {
				iscsiView.Addrs = append(iscsiView.Addrs, net.JoinHostPort(ifc.IP, port))
			}
		}
	case !running:
		iscsiView.State = "off"
		iscsiView.Detail = "The network boot server is off."
	case targets == 0:
		iscsiView.State = "idle"
		iscsiView.Detail = "No ISO or virtual disk is registered as a target."
	default:
		iscsiView.State = "error"
		iscsiView.Detail = lastErrText(iscsiView.Stats, serverErr)
		if iscsiView.Detail == "" {
			iscsiView.Detail = "It did not start. See the iSCSI page."
		}
	}
	out = append(out, iscsiView)

	agentView := svcView{ID: "agent", Name: "Remote helper", Stats: a.svc.snapshot("agent")}
	agentView.Stats.Sessions = agents
	if agents > 0 {
		agentView.State = "on"
		agentView.Summary = "Shows the screen and accepts keyboard and commands from this dashboard."
		agentView.Detail = fmt.Sprintf("%d helper(s) connected.", agents)
		agentView.Stats.Last = agentLast
	} else {
		agentView.State = "idle"
		agentView.Summary = "Starts inside Windows PE or a Linux live system and connects back here."
		agentView.Detail = "No helper is connected."
	}
	out = append(out, agentView)

	return out
}

func lastErrText(m svcMeter, fallback string) string {
	if m.LastErr != "" {
		return m.LastErr
	}
	return fallback
}
