package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode"
)

const (
	dhcpAutoLeaseMins = 24 * 60
	dhcpMaxLeaseMins  = 365 * 24 * 60
	dhcpMaxPoolSize   = 65536
)

// DHCPSettings are the optional customisations for Bootbeam's built-in full
// DHCP server. Empty fields (and a zero lease time) keep the automatic
// behaviour: a pool from the selected connection's subnet, Bootbeam advertised
// as gateway and DNS, and a 24 hour lease.
type DHCPSettings struct {
	PoolStart string `json:"poolStart,omitempty"`
	PoolEnd   string `json:"poolEnd,omitempty"`
	Gateway   string `json:"gateway,omitempty"`
	DNS       string `json:"dns,omitempty"`
	Domain    string `json:"domain,omitempty"`
	LeaseMins int    `json:"leaseMins,omitempty"`
}

func (s DHCPSettings) normalized() DHCPSettings {
	s.PoolStart = strings.TrimSpace(s.PoolStart)
	s.PoolEnd = strings.TrimSpace(s.PoolEnd)
	s.Gateway = strings.TrimSpace(s.Gateway)
	s.DNS = strings.TrimSpace(s.DNS)
	s.Domain = strings.TrimSpace(s.Domain)
	return s
}

func isDHCPNone(s string) bool {
	return strings.EqualFold(strings.TrimSpace(s), "none")
}

func ipFromU32(v uint32) net.IP {
	ip := make(net.IP, 4)
	binary.BigEndian.PutUint32(ip, v)
	return ip
}

func ipToU32(ip net.IP) uint32 {
	return binary.BigEndian.Uint32(ip.To4())
}

// dhcpEffective is one interface's resolved DHCP behaviour after automatic
// values and custom settings are combined.
type dhcpEffective struct {
	network, bcast, server net.IP
	mask                   net.IPMask
	poolStart, poolEnd     net.IP
	gateway                net.IP // nil = do not advertise a router
	dns                    []net.IP
	domain                 string
	lease                  time.Duration
	auto                   bool
}

func (e dhcpEffective) gatewayText() string {
	if e.gateway == nil {
		return "none"
	}
	return e.gateway.String()
}

// resolve combines the custom settings with one interface's IPv4 subnet.
func (s DHCPSettings) resolve(ifc ifaceInfo) (dhcpEffective, error) {
	network, mask, err := dhcpSubnet(ifc)
	if err != nil {
		return dhcpEffective{}, err
	}
	serverIP := net.ParseIP(ifc.IP).To4()
	if serverIP == nil {
		return dhcpEffective{}, fmt.Errorf("missing IPv4 address")
	}
	bcast := make(net.IP, 4)
	for i := range bcast {
		bcast[i] = network[i] | ^mask[i]
	}
	e := dhcpEffective{
		network: network, bcast: bcast, server: serverIP, mask: mask,
		domain: s.Domain, lease: time.Duration(dhcpAutoLeaseMins) * time.Minute,
	}
	ones, _ := mask.Size()
	subnetText := fmt.Sprintf("%s/%d", network, ones)

	switch {
	case s.PoolStart == "" && s.PoolEnd == "":
		e.auto = true
		start := ipToU32(network) + 2
		end := ipToU32(bcast) - 1
		if limit := ipToU32(network) + 254; end > limit {
			end = limit
		}
		if start > end {
			return dhcpEffective{}, fmt.Errorf("subnet %s has no automatic pool addresses", subnetText)
		}
		e.poolStart, e.poolEnd = ipFromU32(start), ipFromU32(end)
	case s.PoolStart == "" || s.PoolEnd == "":
		return dhcpEffective{}, fmt.Errorf("set both the first and last pool address, or leave both empty for automatic")
	default:
		start := net.ParseIP(s.PoolStart).To4()
		end := net.ParseIP(s.PoolEnd).To4()
		if start == nil || end == nil {
			return dhcpEffective{}, fmt.Errorf("pool range %q - %q is not two IPv4 addresses", s.PoolStart, s.PoolEnd)
		}
		if !start.Mask(mask).Equal(network) || !end.Mask(mask).Equal(network) {
			return dhcpEffective{}, fmt.Errorf("pool %s - %s is outside this connection's subnet %s", start, end, subnetText)
		}
		if start.Equal(network) || start.Equal(bcast) || end.Equal(network) || end.Equal(bcast) {
			return dhcpEffective{}, fmt.Errorf("pool %s - %s includes the network or broadcast address", start, end)
		}
		lo, hi := ipToU32(start), ipToU32(end)
		if lo > hi {
			return dhcpEffective{}, fmt.Errorf("pool start %s is after pool end %s", start, end)
		}
		if hi-lo+1 > dhcpMaxPoolSize {
			return dhcpEffective{}, fmt.Errorf("pool %s - %s is too large (at most %d addresses)", start, end, dhcpMaxPoolSize)
		}
		e.poolStart = append(net.IP(nil), start...)
		e.poolEnd = append(net.IP(nil), end...)
	}

	switch {
	case s.Gateway == "":
		e.gateway = serverIP
	case isDHCPNone(s.Gateway):
		e.gateway = nil
	default:
		gw := net.ParseIP(s.Gateway).To4()
		if gw == nil {
			return dhcpEffective{}, fmt.Errorf("gateway %q is not an IPv4 address (use none to omit it)", s.Gateway)
		}
		if !gw.Mask(mask).Equal(network) || gw.Equal(network) || gw.Equal(bcast) {
			return dhcpEffective{}, fmt.Errorf("gateway %s is not a usable host address on subnet %s", gw, subnetText)
		}
		e.gateway = gw
	}

	switch {
	case s.DNS == "":
		e.dns = []net.IP{serverIP}
	case isDHCPNone(s.DNS):
		e.dns = nil
	default:
		fields := strings.FieldsFunc(s.DNS, func(r rune) bool {
			return r == ',' || r == ';' || unicode.IsSpace(r)
		})
		if len(fields) == 0 || len(fields) > 8 {
			return dhcpEffective{}, fmt.Errorf("enter 1 to 8 DNS server addresses separated by commas")
		}
		seen := map[string]bool{}
		for _, f := range fields {
			ip := net.ParseIP(f).To4()
			if ip == nil {
				return dhcpEffective{}, fmt.Errorf("DNS server %q is not an IPv4 address (use none to omit it)", f)
			}
			if !seen[ip.String()] {
				seen[ip.String()] = true
				e.dns = append(e.dns, ip)
			}
		}
	}

	if s.Domain != "" {
		if len(s.Domain) > 253 {
			return dhcpEffective{}, fmt.Errorf("domain name is too long")
		}
		for _, label := range strings.Split(s.Domain, ".") {
			if len(label) == 0 || len(label) > 63 {
				return dhcpEffective{}, fmt.Errorf("domain name %q has an empty or too long label", s.Domain)
			}
			for i, r := range label {
				ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_'
				if !ok || (r == '-' && (i == 0 || i == len(label)-1)) {
					return dhcpEffective{}, fmt.Errorf("domain name %q is not valid", s.Domain)
				}
			}
		}
	}

	if s.LeaseMins != 0 {
		if s.LeaseMins < 1 || s.LeaseMins > dhcpMaxLeaseMins {
			return dhcpEffective{}, fmt.Errorf("lease time must be between 1 and %d minutes", dhcpMaxLeaseMins)
		}
		e.lease = time.Duration(s.LeaseMins) * time.Minute
	}
	return e, nil
}

// usable says whether ip may be handed to a client under these settings.
func (e dhcpEffective) usable(ip net.IP) bool {
	ip = ip.To4()
	if ip == nil || !ip.Mask(e.mask).Equal(e.network) || ip.Equal(net.IPv4zero) {
		return false
	}
	if ip.Equal(e.network) || ip.Equal(e.bcast) || ip.Equal(e.server) {
		return false
	}
	if e.gateway != nil && ip.Equal(e.gateway) {
		return false
	}
	if e.auto && ip.Equal(ipFromU32(ipToU32(e.network)+1)) {
		// Keep the first host address for the conventional network gateway.
		return false
	}
	for _, d := range e.dns {
		if ip.Equal(d) {
			return false
		}
	}
	v := ipToU32(ip)
	return v >= ipToU32(e.poolStart) && v <= ipToU32(e.poolEnd)
}

func (e dhcpEffective) hasUsable() bool {
	lo, hi := ipToU32(e.poolStart), ipToU32(e.poolEnd)
	for v := lo; v <= hi; v++ {
		if e.usable(ipFromU32(v)) {
			return true
		}
	}
	return false
}

func (s DHCPSettings) validate(ifaces []ifaceInfo) error {
	if len(ifaces) == 0 {
		return fmt.Errorf("pick at least one network connection first")
	}
	s = s.normalized()
	for _, ifc := range ifaces {
		name := ifc.Name
		if name == "" {
			name = ifc.IP
		}
		eff, err := s.resolve(ifc)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if !eff.hasUsable() {
			return fmt.Errorf("%s: the pool %s - %s has no usable address (server %s, gateway %s and any DNS server inside the pool are excluded)",
				name, eff.poolStart, eff.poolEnd, eff.server, eff.gatewayText())
		}
	}
	return nil
}

// ifacesByIP returns the local connections matching ips, in system order.
func ifacesByIP(ips []string) []ifaceInfo {
	want := map[string]bool{}
	for _, ip := range ips {
		want[ip] = true
	}
	var out []ifaceInfo
	seen := map[string]bool{}
	for _, i := range localIfaces() {
		if want[i.IP] && !seen[i.Name] {
			seen[i.Name] = true
			i.Selected = true
			out = append(out, i)
		}
	}
	return out
}

func (a *App) dhcpConfig() DHCPSettings {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.st.Config.DHCP.normalized()
}

type dhcpLeaseView struct {
	Key     string    `json:"key"`
	MAC     string    `json:"mac"`
	IP      string    `json:"ip"`
	Expires time.Time `json:"expires"`
	Scope   string    `json:"scope"`
}

func (a *App) dhcpLeaseViews() []dhcpLeaseView {
	a.dhcpLeaseMu.Lock()
	defer a.dhcpLeaseMu.Unlock()
	now := time.Now()
	out := make([]dhcpLeaseView, 0, len(a.dhcpLeases))
	for key, l := range a.dhcpLeases {
		if !l.Expires.After(now) {
			continue
		}
		mac := key
		if i := strings.LastIndexByte(key, '/'); i >= 0 {
			mac = key[i+1:]
		}
		out = append(out, dhcpLeaseView{Key: key, MAC: mac, IP: l.IP.String(), Expires: l.Expires, Scope: l.Scope})
	}
	sort.Slice(out, func(i, j int) bool {
		if a, b := net.ParseIP(out[i].IP).To4(), net.ParseIP(out[j].IP).To4(); a != nil && b != nil && !a.Equal(b) {
			return ipToU32(a) < ipToU32(b)
		}
		return out[i].MAC < out[j].MAC
	})
	return out
}

func (a *App) releaseDHCPLeases(key string) int {
	a.dhcpLeaseMu.Lock()
	n := 0
	if key == "" {
		n = len(a.dhcpLeases)
		a.dhcpLeases = map[string]dhcpLease{}
	} else if _, ok := a.dhcpLeases[key]; ok {
		delete(a.dhcpLeases, key)
		n = 1
	}
	a.dhcpLeaseMu.Unlock()
	if n > 0 {
		a.persistDHCPLeases()
	}
	return n
}

type dhcpIfaceView struct {
	Name      string   `json:"name"`
	IP        string   `json:"ip"`
	Mask      string   `json:"mask"`
	Subnet    string   `json:"subnet,omitempty"`
	PoolStart string   `json:"poolStart,omitempty"`
	PoolEnd   string   `json:"poolEnd,omitempty"`
	Gateway   string   `json:"gateway,omitempty"`
	DNS       []string `json:"dns"`
	Domain    string   `json:"domain,omitempty"`
	LeaseMins int      `json:"leaseMins"`
	Auto      bool     `json:"auto"`
	Error     string   `json:"error,omitempty"`
}

// dhcpView is the DHCP section of /api/status: saved custom settings, the
// resolved settings for each selected connection, and active leases.
func (a *App) dhcpView() map[string]any {
	a.mu.Lock()
	mode := a.st.Config.DHCPMode
	cfg := a.st.Config.DHCP.normalized()
	a.mu.Unlock()
	if mode != dhcpModeServer {
		mode = dhcpModeProxy
	}
	ifaces := a.selectedIfaces()
	list := make([]dhcpIfaceView, 0, len(ifaces))
	for _, ifc := range ifaces {
		v := dhcpIfaceView{Name: ifc.Name, IP: ifc.IP, Mask: ifc.Mask, DNS: []string{}, LeaseMins: dhcpAutoLeaseMins,
			Auto: cfg.PoolStart == "" && cfg.PoolEnd == ""}
		network, mask, err := dhcpSubnet(ifc)
		if err != nil {
			v.Error = err.Error()
		} else {
			ones, _ := mask.Size()
			v.Subnet = fmt.Sprintf("%s/%d", network, ones)
			eff, err := cfg.resolve(ifc)
			if err != nil {
				v.Error = err.Error()
			} else {
				v.PoolStart = eff.poolStart.String()
				v.PoolEnd = eff.poolEnd.String()
				if eff.gateway != nil {
					v.Gateway = eff.gateway.String()
				}
				for _, d := range eff.dns {
					v.DNS = append(v.DNS, d.String())
				}
				v.Domain = eff.domain
				v.LeaseMins = int(eff.lease / time.Minute)
				v.Auto = eff.auto
			}
		}
		list = append(list, v)
	}
	return map[string]any{
		"mode":          mode,
		"settings":      cfg,
		"interfaces":    list,
		"leases":        a.dhcpLeaseViews(),
		"autoLeaseMins": dhcpAutoLeaseMins,
	}
}

// hDHCP saves the DHCP mode and the full-DHCP custom settings, or releases
// leases. Sending only {"mode":...} keeps the saved custom settings.
func (a *App) hDHCP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Action   string        `json:"action"`
		Mode     string        `json:"mode"`
		Key      string        `json:"key"`
		Settings *DHCPSettings `json:"settings"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	switch req.Action {
	case "release":
		a.releaseDHCPLeases(req.Key)
		a.notify()
		writeJSON(w, map[string]any{"dhcp": a.dhcpView()})
		return
	case "releaseAll":
		a.releaseDHCPLeases("")
		a.notify()
		writeJSON(w, map[string]any{"dhcp": a.dhcpView()})
		return
	case "", "save":
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}

	a.mu.Lock()
	mode := a.st.Config.DHCPMode
	cfg := a.st.Config.DHCP.normalized()
	ips := append([]string(nil), a.st.Config.IPs...)
	a.mu.Unlock()
	if mode != dhcpModeServer {
		mode = dhcpModeProxy
	}
	if req.Mode != "" {
		if req.Mode != dhcpModeProxy && req.Mode != dhcpModeServer {
			http.Error(w, "DHCP mode must be proxy or server", http.StatusBadRequest)
			return
		}
		mode = req.Mode
	}
	if req.Settings != nil {
		cfg = req.Settings.normalized()
	}
	ifaces := ifacesByIP(ips)
	if len(ifaces) == 0 {
		ifaces = a.selectedIfaces()
	}
	if err := cfg.validate(ifaces); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	a.mu.Lock()
	a.st.Config.DHCP = cfg
	a.st.Config.DHCPMode = mode
	a.saveLocked()
	was := a.running
	a.mu.Unlock()

	resp := map[string]any{}
	if was {
		a.stopNetboot()
		if err := a.startNetboot(); err != nil {
			resp["error"] = err.Error()
		}
	}
	a.notify()
	resp["dhcp"] = a.dhcpView()
	writeJSON(w, resp)
}
