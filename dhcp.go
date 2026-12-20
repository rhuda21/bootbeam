package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"time"
)

const (
	dhcpModeProxy           = "proxy"
	dhcpModeServer          = "server"
	dhcpLeaseTime           = 24 * time.Hour
	dhcpUserClassCustomIPXE = "BootbeamCustom"
)

type dhcpLease struct {
	IP      net.IP    `json:"ip"`
	Expires time.Time `json:"expires"`
	Scope   string    `json:"scope"`
}

type dhcpSrv struct{ conns []net.PacketConn }

func (d *dhcpSrv) Close() error {
	for _, c := range d.conns {
		c.Close()
	}
	return nil
}

func startDHCP(a *App, ifc ifaceInfo) (*dhcpSrv, error) {
	mode := a.dhcpMode()
	if mode == dhcpModeServer {
		if _, err := a.dhcpConfig().resolve(ifc); err != nil {
			return nil, fmt.Errorf("full DHCP needs valid settings on %s: %w", ifc.Name, err)
		}
	}
	d := &dhcpSrv{}
	c67, err := listenOnIface(ifc, 67)
	if err != nil {
		return nil, err
	}
	d.conns = append(d.conns, c67)
	go a.dhcpLoop(c67, 67, ifc)
	if c4011, err := listenOnIface(ifc, 4011); err == nil {
		d.conns = append(d.conns, c4011)
		go a.dhcpLoop(c4011, 4011, ifc)
	} else {
		log.Printf("note: could not open port 4011 on %s: %v", ifc.Name, err)
	}
	return d, nil
}

func (a *App) dhcpMode() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.st.Config.DHCPMode == dhcpModeServer {
		return dhcpModeServer
	}
	return dhcpModeProxy
}

func (a *App) dhcpLoop(pc net.PacketConn, port int, ifc ifaceInfo) {
	buf := make([]byte, 2048)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			return // socket closed
		}
		if n < 241 {
			continue
		}
		a.handleDHCP(pc, from, append([]byte(nil), buf[:n]...), port, ifc)
	}
}

func parseDHCPOpts(b []byte) map[byte][]byte {
	o := map[byte][]byte{}
	for i := 0; i < len(b); {
		c := b[i]
		if c == 0 {
			i++
			continue
		}
		if c == 255 || i+1 >= len(b) {
			break
		}
		l := int(b[i+1])
		if i+2+l > len(b) {
			break
		}
		o[c] = b[i+2 : i+2+l]
		i += 2 + l
	}
	return o
}

func macString(b []byte) string {
	parts := make([]string, len(b))
	for i, x := range b {
		parts[i] = fmt.Sprintf("%02x", x)
	}
	return strings.Join(parts, ":")
}

func dhcpSubnet(ifc ifaceInfo) (net.IP, net.IPMask, error) {
	ip := net.ParseIP(ifc.IP).To4()
	maskIP := net.ParseIP(ifc.Mask).To4()
	if ip == nil || maskIP == nil {
		return nil, nil, fmt.Errorf("missing IPv4 address or netmask")
	}
	mask := net.IPMask(maskIP)
	if ones, bits := mask.Size(); bits != 32 || ones < 1 || ones > 30 {
		return nil, nil, fmt.Errorf("unsupported IPv4 netmask %s", mask)
	}
	return ip.Mask(mask), mask, nil
}

func (a *App) offerDHCPLease(ifc ifaceInfo, eff dhcpEffective, mac string, requested net.IP) (net.IP, bool) {
	scope := eff.network.String() + "/" + net.IP(eff.mask).String()
	key := scope + "/" + mac
	now := time.Now()

	a.dhcpLeaseMu.Lock()
	defer a.dhcpLeaseMu.Unlock()
	if a.dhcpLeases == nil {
		a.dhcpLeases = map[string]dhcpLease{}
	}
	for k, lease := range a.dhcpLeases {
		if !lease.Expires.After(now) {
			delete(a.dhcpLeases, k)
		}
	}
	usable := eff.usable
	occupied := func(ip net.IP, except string) bool {
		for k, lease := range a.dhcpLeases {
			if k != except && lease.Scope == scope && lease.IP.Equal(ip) {
				return true
			}
		}
		return false
	}

	if old, ok := a.dhcpLeases[key]; ok {
		if len(requested) == 0 {
			// Prefer the client's previous address when the pool still allows it.
			if oldIP := old.IP.To4(); oldIP != nil && eff.usable(oldIP) && !occupied(oldIP, key) {
				requested = oldIP
			}
		} else if requested.Equal(old.IP) {
			requested = old.IP
		}
	}
	if len(requested) != 0 {
		requested = requested.To4()
		if requested != nil && usable(requested) && !occupied(requested, key) {
			a.dhcpLeases[key] = dhcpLease{IP: append(net.IP(nil), requested...), Expires: now.Add(eff.lease), Scope: scope}
			return append(net.IP(nil), requested...), true
		}
		return nil, false
	}

	start := ipToU32(eff.poolStart)
	end := ipToU32(eff.poolEnd)
	for candidate := start; candidate <= end; candidate++ {
		ip := ipFromU32(candidate)
		if usable(ip) && !occupied(ip, key) {
			a.dhcpLeases[key] = dhcpLease{IP: ip, Expires: now.Add(eff.lease), Scope: scope}
			return append(net.IP(nil), ip...), true
		}
	}
	return nil, false
}

func (a *App) persistDHCPLeases() {
	a.dhcpLeaseMu.Lock()
	defer a.dhcpLeaseMu.Unlock()
	leases := make(map[string]dhcpLease, len(a.dhcpLeases))
	for key, lease := range a.dhcpLeases {
		lease.IP = append(net.IP(nil), lease.IP...)
		leases[key] = lease
	}
	a.mu.Lock()
	a.st.DHCPLeases = leases
	a.saveLocked()
	a.mu.Unlock()
}

func appendDHCPOption(packet []byte, code byte, value []byte) []byte {
	packet = append(packet, code, byte(len(value)))
	return append(packet, value...)
}

func (a *App) handleDHCP(pc net.PacketConn, from net.Addr, p []byte, port int, ifc ifaceInfo) {
	if p[0] != 1 || !bytes.Equal(p[236:240], []byte{99, 130, 83, 99}) {
		return
	}
	o := parseDHCPOpts(p[240:])
	mt := o[53]
	if len(mt) != 1 {
		return
	}
	isPXE := strings.HasPrefix(string(o[60]), "PXEClient")
	userClass := strings.TrimSpace(string(o[77]))
	isCustomIPXE := userClass == dhcpUserClassCustomIPXE
	isIPXE := strings.Contains(userClass, "iPXE")
	hlen := minDHCP(p[2], 16)
	mac := macString(p[28 : 28+hlen])
	mode := a.dhcpMode()
	var eff dhcpEffective
	if mode == dhcpModeServer {
		var err error
		eff, err = a.dhcpConfig().resolve(ifc)
		if err != nil {
			log.Printf("DHCP: %v", err)
			return
		}
	}
	var reply byte
	var offered net.IP
	switch {
	case mode == dhcpModeProxy:
		if !isPXE {
			return
		}
		switch {
		case mt[0] == 1 && port == 67: // DISCOVER -> OFFER
			reply = 2
		case mt[0] == 3 && port == 4011: // proxy REQUEST -> ACK
			reply = 5
		default:
			return
		}
	case mode == dhcpModeServer && port == 67:
		switch mt[0] {
		case 1: // DISCOVER -> OFFER
			var ok bool
			offered, ok = a.offerDHCPLease(ifc, eff, mac, nil)
			if !ok {
				return
			}
			reply = 2
		case 3: // REQUEST -> ACK
			if len(o[54]) == 4 && !net.IP(o[54]).Equal(net.ParseIP(ifc.IP).To4()) {
				return // The client selected another DHCP server.
			}
			requested := net.IP(o[50])
			if len(requested) == 0 && !net.IP(p[12:16]).Equal(net.IPv4zero) {
				requested = net.IP(p[12:16])
			}
			var ok bool
			offered, ok = a.offerDHCPLease(ifc, eff, mac, requested)
			if !ok {
				a.svcError("dhcp", mac, "", "requested address is unavailable")
				reply = 6 // NAK invalid or unavailable requested address.
				break
			}
			reply = 5
		default:
			return
		}
	case mode == dhcpModeServer && isPXE && mt[0] == 3 && port == 4011:
		reply = 5 // PXE firmware may still use the separate proxyDHCP exchange.
	default:
		return
	}

	arch := 0
	if v := o[93]; len(v) == 2 {
		arch = int(v[0])<<8 | int(v[1])
	}
	var file, archName string
	if isPXE && reply != 6 {
		switch arch {
		case 0:
			archName, file = "BIOS", "undionly.kpxe"
		case 7, 9:
			archName, file = "UEFI x64", "ipxe.efi"
		case 11:
			archName, file = "UEFI ARM64", "snponly-arm64.efi"
		default:
			if mode == dhcpModeProxy {
				log.Printf("DHCP: %s uses unsupported firmware type %d", mac, arch)
				a.svcError("dhcp", mac, fmt.Sprintf("type %d", arch), "unsupported firmware type")
				a.touch("", mac, fmt.Sprintf("type %d", arch), "Unsupported firmware type", "")
				return
			}
		}
		if file != "" {
			// With Secure Boot mode on, a 64-bit UEFI computer gets the signed
			// shim, which then loads the signed iPXE from the same folder.
			if sb := a.sbLoader(arch); sb != "" {
				file = sb
				archName += " (Secure Boot)"
			}
			status := "Sent iPXE loader"
			chain := false
			if isIPXE && !isCustomIPXE {
				chain = chainStockIPXE(mac, p[4:8])
			}
			switch {
			case isCustomIPXE:
				file = fmt.Sprintf("http://%s:%s/boot.ipxe", ifc.IP, a.httpPort)
				archName = "Custom iPXE"
				status = "Custom iPXE is loading the menu"
			case isIPXE && chain:
				// A stock iPXE (a NIC ROM, QEMU's built-in one) is sent
				// Bootbeam's own loader once, which then loads the menu.
				status = "Sending Bootbeam's iPXE to a stock iPXE client"
			case isIPXE:
				// The loader it chained into is not the custom build (the
				// official one has no BootbeamCustom user class), so go on to
				// the menu instead of sending the loader forever.
				file = fmt.Sprintf("http://%s:%s/boot.ipxe", ifc.IP, a.httpPort)
				archName = "iPXE"
				status = "iPXE is loading the menu"
			}
			if reply == 2 {
				log.Printf("DHCP: PXE request from %s (%s, user-class=%q) -> %s",
					mac, archName, userClass, file)
			}
			a.touch("", mac, archName, status, "")
		}
	}

	srv := net.ParseIP(ifc.IP).To4()
	r := make([]byte, 240)
	r[0] = 2
	r[1], r[2] = p[1], p[2]
	copy(r[4:8], p[4:8])
	copy(r[10:12], p[10:12])
	if mode == dhcpModeServer && reply != 6 {
		if len(offered) == 4 {
			copy(r[16:20], offered)
		} else {
			copy(r[12:16], p[12:16])
		}
	} else if reply == 5 {
		copy(r[12:16], p[12:16])
	}
	copy(r[20:24], srv)
	copy(r[24:28], p[24:28])
	copy(r[28:44], p[28:44])
	copy(r[108:235], file)
	copy(r[236:240], []byte{99, 130, 83, 99})
	r = appendDHCPOption(r, 53, []byte{reply})
	r = appendDHCPOption(r, 54, srv)
	if mode == dhcpModeServer && port == 67 && reply != 6 {
		r = appendDHCPOption(r, 1, []byte(eff.mask))
		if eff.gateway != nil {
			r = appendDHCPOption(r, 3, eff.gateway.To4())
		}
		if len(eff.dns) > 0 {
			var dns []byte
			for _, d := range eff.dns {
				dns = append(dns, d.To4()...)
			}
			r = appendDHCPOption(r, 6, dns)
		}
		lease := make([]byte, 4)
		binary.BigEndian.PutUint32(lease, uint32(eff.lease.Seconds()))
		r = appendDHCPOption(r, 51, lease)
		if eff.domain != "" {
			r = appendDHCPOption(r, 15, []byte(eff.domain))
		}
	}
	if mode == dhcpModeServer && port == 67 && reply == 5 && len(offered) == 4 {
		a.persistDHCPLeases()
	}
	if isPXE && reply != 6 {
		r = appendDHCPOption(r, 60, []byte("PXEClient"))
		if g := o[97]; len(g) > 0 && len(g) <= 255 {
			r = appendDHCPOption(r, 97, g)
		}
		r = appendDHCPOption(r, 43, []byte{6, 1, 8, 255})
	}
	r = append(r, 255)
	for len(r) < 300 {
		r = append(r, 0)
	}

	broadcast := net.ParseIP(ifc.Bcast)
	if mode == dhcpModeServer {
		broadcast = net.IPv4bcast
	}
	dst := &net.UDPAddr{IP: broadcast, Port: 68}
	if ua, ok := from.(*net.UDPAddr); ok {
		if gi := net.IP(p[24:28]); !gi.Equal(net.IPv4zero) {
			dst = &net.UDPAddr{IP: gi, Port: 67}
		} else if mode == dhcpModeServer {
			if reply != 6 && !net.IP(p[12:16]).Equal(net.IPv4zero) && p[10]&0x80 == 0 {
				dst = &net.UDPAddr{IP: net.IP(p[12:16]), Port: 68}
			} else if reply == 5 && p[10]&0x80 == 0 && !ua.IP.IsUnspecified() {
				dst = &net.UDPAddr{IP: offered, Port: 68}
			}
		} else if reply == 5 && !ua.IP.IsUnspecified() {
			dst = ua
		}
	}
	if _, err := pc.WriteTo(r, dst); err != nil {
		log.Println("DHCP reply failed:", err)
		a.svcError("dhcp", mac, file, err.Error())
		return
	}
	if mode == dhcpModeServer {
		action := map[byte]string{2: "OFFER", 5: "ACK", 6: "NAK"}[reply]
		if len(offered) == 4 {
			log.Printf("DHCP: full server %s %s to %s (%s)", action, offered, mac, dst)
		} else {
			log.Printf("DHCP: full server %s to %s (%s)", action, mac, dst)
		}
	}
	a.svcRequest("dhcp", mac, file)
}

func minDHCP(a, b byte) int {
	if int(a) < int(b) {
		return int(a)
	}
	return int(b)
}

// stockChain remembers, per computer, when a stock iPXE was last sent Bootbeam's
// loader to chain into.
var stockChain sync.Map // mac -> stockChainEntry

type stockChainEntry struct {
	xid   [4]byte
	at    time.Time
	chain bool
}

// chainStockIPXE decides whether a stock iPXE client (user class "iPXE") should
// be sent Bootbeam's loader file. It says yes the first time. When the same
// computer asks again from a new DHCP exchange within two minutes it is the
// loader it just chained into, so the answer is no and it gets the menu
// instead. Packets of one exchange (offer and ack) share a transaction id and
// get the same answer.
func chainStockIPXE(mac string, xid []byte) bool {
	var x [4]byte
	copy(x[:], xid)
	now := time.Now()
	if v, ok := stockChain.Load(mac); ok {
		e := v.(stockChainEntry)
		if e.xid == x {
			return e.chain
		}
		if now.Sub(e.at) < 2*time.Minute && e.chain {
			stockChain.Store(mac, stockChainEntry{xid: x, at: now, chain: false})
			return false
		}
	}
	stockChain.Store(mac, stockChainEntry{xid: x, at: now, chain: true})
	return true
}
