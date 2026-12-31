package main

import (
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// The network card a computer boots from. iPXE sends the card's PCI
// configuration space, which holds the same identifiers Windows uses to name
// the device in its registry.

// pciFunc is one PCI device: the network card or a bridge on the way to it.
type pciFunc struct {
	Loc    int    `json:"loc"` // bus<<8 | device<<3 | function
	Vendor uint16 `json:"vendor"`
	Device uint16 `json:"device"`
	Subsys uint32 `json:"subsys"` // subsystem device<<16 | subsystem vendor
	Rev    byte   `json:"rev"`
	Class  uint32 `json:"class"`
	PCIe   bool   `json:"pcie,omitempty"`
	// Bridges only: the bus behind it.
	Secondary int `json:"secondary,omitempty"`
}

type nicCard struct {
	pciFunc
	Maker string `json:"maker,omitempty"` // of the computer, from its firmware
	// Bridges lists the bridges found below bus Loc>>8. Scanned is set when
	// the search has been done.
	Bridges []pciFunc `json:"bridges,omitempty"`
	Scanned bool      `json:"scanned,omitempty"`
}

func (p pciFunc) bus() int   { return p.Loc >> 8 }
func (p pciFunc) devfn() int { return p.Loc & 0xff }

// hardware is the device name Windows uses below Enum\PCI.
func (p pciFunc) hardware() string {
	return fmt.Sprintf("VEN_%04X&DEV_%04X&SUBSYS_%08X&REV_%02X", p.Vendor, p.Device, p.Subsys, p.Rev)
}

// parsePCIConfig reads configuration space as iPXE prints it: one number in
// hexadecimal, so the last byte comes first.
func parsePCIConfig(loc int, text string) (pciFunc, bool) {
	b, err := hex.DecodeString(strings.TrimSpace(text))
	if err != nil || len(b) < 64 || loc < 0 || loc > 0xffff {
		return pciFunc{}, false
	}
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
	p := pciFunc{Loc: loc, Vendor: regLE.Uint16(b), Device: regLE.Uint16(b[2:]), Rev: b[8],
		Class: uint32(b[11])<<16 | uint32(b[10])<<8 | uint32(b[9])}
	if p.Vendor == 0 || p.Vendor == 0xffff {
		return pciFunc{}, false
	}
	bridge := b[14]&0x7f == 1
	if bridge {
		p.Secondary = int(b[25])
	} else {
		p.Subsys = regLE.Uint32(b[44:])
	}
	if b[6]&0x10 != 0 {
		for at, n := int(b[52]&^3), 0; at >= 64 && at+8 <= len(b) && n < 48; at, n = int(b[at+1]&^3), n+1 {
			switch b[at] {
			case 0x10:
				p.PCIe = true
			case 0x0d:
				if bridge {
					p.Subsys = regLE.Uint32(b[at+4:])
				}
			}
		}
	}
	return p, true
}

// winParentPrefix is how Windows shortens the path of a parent device in the
// names of the devices behind it.
func winParentPrefix(level int, parent string) string {
	var x uint32
	for _, c := range strings.ToUpper(parent) {
		x = x*37 + uint32(c)
	}
	x *= 314159269
	if int32(x) < 0 {
		x = -x
	}
	return fmt.Sprintf("%x&%x&0", level, x%1000000007)
}

// pciRoots lists the names Windows may give the first PCI bus. Which one it is
// depends on the firmware, so all likely ones are prepared.
func (c nicCard) pciRoots(known []string) []string {
	maker := strings.ToLower(c.Maker)
	switch {
	case strings.Contains(maker, "vmware"):
		return []string{`ACPI\PNP0A03\2&DABA3FF&1`, `ACPI\PNP0A03\2&DABA3FF&2`, `ACPI\PNP0A03\2&DABA3FF&0`}
	case strings.Contains(maker, "qemu"):
		return []string{`ACPI\PNP0A03\0`, `ACPI\PNP0A08\0`}
	}
	out := []string{`ACPI\PNP0A08\0`, `ACPI\PNP0A03\0`, `ACPI\PNP0A03\2&DABA3FF&0`, `ACPI\PNP0A08\2&DABA3FF&0`}
	for _, k := range known {
		have := false
		for _, o := range out {
			have = have || strings.EqualFold(o, k)
		}
		if !have {
			out = append(out, k)
		}
	}
	return out
}

// instances lists the names this card may get below Enum\PCI\<hardware>, the
// most likely first.
func (c nicCard) instances(mac []byte, roots []string) []string {
	var out []string
	// Many PCI Express cards carry a serial number made from the MAC address.
	if c.PCIe && len(mac) == 6 {
		if c.Vendor == 0x15ad {
			out = append(out, fmt.Sprintf("FF%02X%02X%02X%02X%02X%02XFE%02X", mac[2], mac[1], mac[0], mac[5], mac[4], mac[3], c.devfn()))
		} else if c.Vendor == 0x10ec {
			out = append(out, fmt.Sprintf("%02X%02X%02X%02X%02X%02X0000%02X", mac[5], mac[4], mac[3], mac[2], mac[1], mac[0], c.devfn()))
		} else {
			out = append(out, fmt.Sprintf("%02X%02X%02XFFFF%02X%02X%02X%02X", mac[0], mac[1], mac[2], mac[3], mac[4], mac[5], c.devfn()))
		}
	}
	// The bridges from the first bus to the card.
	var path []pciFunc
	for bus := c.bus(); bus != 0; {
		found := false
		for _, b := range c.Bridges {
			if b.Secondary == bus && b.bus() < bus {
				path = append([]pciFunc{b}, path...)
				bus, found = b.bus(), true
				break
			}
		}
		if !found {
			return out
		}
	}
	for _, root := range roots {
		parent, where, level := root, "", 3
		for _, b := range path {
			where = fmt.Sprintf("%02X", b.devfn()) + where
			parent = `PCI\` + b.hardware() + `\` + winParentPrefix(level, parent) + "&" + where
			level++
		}
		out = append(out, winParentPrefix(level, parent)+"&"+fmt.Sprintf("%02X", c.devfn())+where)
	}
	return out
}

func (c nicCard) label() string {
	return fmt.Sprintf("%04x:%04x, bus %d, slot %d", c.Vendor, c.Device, c.bus(), c.devfn()>>3)
}

// nicReport is the part of the first boot script that sends the card. Every
// step may fail: iPXE builds without PCI settings then simply go on booting.
func nicReport(host string) string {
	return "set nicloc ${net0/busloc:uint32} ||\n" +
		"isset ${nicloc} || goto nicdone\n" +
		"chain --autofree http://" + host + "/nic.ipxe?mac=${net0/mac}&loc=${nicloc}&maker=${smbios/manufacturer:uristring}&cfg=${pci/${nicloc}.0.255:hexraw} ||\n" +
		":nicdone\n"
}

// hNIC stores what a computer reports about its network card. For a card
// behind a bridge the answer is a script that reports the bridges as well.
func (a *App) hNIC(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	q := r.URL.Query()
	io.WriteString(w, "#!ipxe\n")
	mac, ok := normalizeClientMAC(strings.ToLower(strings.TrimSpace(q.Get("mac"))))
	// iPXE formats uint32 settings as hexadecimal (for example 0x208).
	// Bridge scan requests may also use decimal locations.
	locValue, err := strconv.ParseUint(q.Get("loc"), 0, 16)
	if !ok || err != nil {
		return
	}
	loc := int(locValue)
	// iPXE returns at most 255 of the 256 bytes, which is all that is needed.
	p, ok := parsePCIConfig(loc, q.Get("cfg"))
	if !ok && q.Get("part") != "done" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.st.Cards == nil {
		a.st.Cards = map[string]*nicCard{}
	}
	card := a.st.Cards[mac]
	switch q.Get("part") {
	case "done":
		if card != nil && !card.Scanned {
			next := *card
			next.Scanned = true
			a.st.Cards[mac] = &next
			a.saveLocked()
		}
		return
	case "bridge":
		if card != nil && p.Secondary > 0 && len(card.Bridges) < 64 {
			for _, b := range card.Bridges {
				if b.Loc == p.Loc {
					return
				}
			}
			next := *card
			next.Bridges = append(append([]pciFunc(nil), card.Bridges...), p)
			a.st.Cards[mac] = &next
			a.saveLocked()
		}
		return
	}
	if p.Class>>16 != 2 {
		return // not a network card
	}
	maker := strings.TrimSpace(q.Get("maker"))
	if len(maker) > 64 {
		maker = maker[:64]
	}
	if card == nil || card.pciFunc != p || card.Maker != maker {
		card = &nicCard{pciFunc: p, Maker: maker}
		a.st.Cards[mac] = card
		a.saveLocked()
	}
	if bus := p.bus(); bus > 0 && bus <= 16 && !card.Scanned {
		fmt.Fprintf(w, `echo Looking up the network card's position ...
set n:int32 0
:next
iseq ${n} %d && goto done ||
iseq ${pci/${n}.14.1:hexraw} 01 && goto bridge ||
iseq ${pci/${n}.14.1:hexraw} 81 && goto bridge ||
:cont
inc n || goto done
goto next
:bridge
imgfetch --name nicbridge http://%s/nic.ipxe?part=bridge&mac=${net0/mac}&loc=${n}&cfg=${pci/${n}.0.255:hexraw} && imgfree nicbridge ||
goto cont
:done
imgfetch --name nicbridge http://%s/nic.ipxe?part=done&mac=${net0/mac}&loc=0 && imgfree nicbridge ||
`, bus<<8, r.Host, r.Host)
	}
}
