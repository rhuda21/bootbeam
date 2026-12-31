package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// "Prepare for this computer". Windows that starts from iSCSI needs its network
// card working before it can read its own disk, so it cannot set up a new card
// by itself. This adds the card to the registry in the computer's overlay, as
// a copy of a network card that Windows on the disk already knows.

const netClass = `{4D36E972-E325-11CE-BFC1-08002BE10318}`

var errNICReady = errors.New("Windows on this disk already knows this computer's network card")

// nicSource gives access to the files of the Windows installation.
type nicSource interface {
	readFile(path string) ([]byte, error)
	names(path string) ([]string, error)
}

type nicPrep struct {
	h      *regHive
	cs     regKey
	src    nicSource
	db     *regHive // the driver database of Windows 8 and later
	card   nicCard
	mac    []byte
	target winTarget
}

// nicDonor is the known card that is copied.
type nicDonor struct {
	hw, inst   string
	enum       regKey
	class      string // number below the network class
	classKey   regKey
	guid       string
	luid       uint32
	infPath    string
	infSection string
}

// ids lists the card's hardware identifiers from exact to general.
func (c nicCard) ids() []string {
	dev := fmt.Sprintf(`PCI\VEN_%04X&DEV_%04X`, c.Vendor, c.Device)
	hw := `PCI\` + c.hardware()
	return []string{hw, hw[:len(hw)-7], fmt.Sprintf("%s&REV_%02X", dev, c.Rev), dev, dev + "&CC_020000", dev + "&CC_0200"}
}

func (p *nicPrep) classes() regKey { return p.h.find(p.cs, `Control\Class\`+netClass) }

// donors lists the network cards that Windows has completely set up.
func (p *nicPrep) donors() []nicDonor {
	h := p.h
	var out []nicDonor
	classes := p.classes()
	for _, d := range h.subkeys(h.find(p.cs, `Enum\PCI`)) {
		for _, i := range h.subkeys(d) {
			class, number, ok := strings.Cut(h.text(i, "Driver"), `\`)
			if !ok || !strings.EqualFold(class, netClass) {
				continue
			}
			c := h.find(classes, number)
			if c == 0 || h.find(c, "Linkage") == 0 || h.text(i, "Service") == "" {
				continue
			}
			g := h.text(c, "NetCfgInstanceId")
			luid := h.dword(c, "NetLuidIndex", ^uint32(0))
			if len(g) != 38 || luid == ^uint32(0) || h.dword(c, "*IfType", 6) != 6 || h.find(p.cs, `Control\Network\`+netClass+`\`+g) == 0 {
				continue
			}
			out = append(out, nicDonor{hw: h.name(d), inst: h.name(i), enum: i, class: number, classKey: c, guid: g, luid: luid,
				infPath: h.text(c, "InfPath"), infSection: h.text(c, "InfSection")})
		}
	}
	return out
}

func (p *nicPrep) inf(path string) *winInf {
	b, err := p.src.readFile(path)
	if err != nil {
		return nil
	}
	f := parseWinInf(b)
	if len(f.sections["manufacturer"]) == 0 {
		return nil
	}
	return f
}

// pickDonor prefers a card that uses the driver the new card needs too. The
// match is nil when the driver's INF file could not be read.
func (p *nicPrep) pickDonor(list []nicDonor) (nicDonor, *infMatch, bool) {
	device := fmt.Sprintf("VEN_%04X&DEV_%04X&", p.card.Vendor, p.card.Device)
	infs := map[string]*winInf{}
	best, bestScore := -1, -1
	var bestMatch *infMatch
	for i, d := range list {
		score := 0
		var m *infMatch
		if d.infPath != "" {
			f, seen := infs[d.infPath]
			if !seen {
				f = p.inf(`Windows\INF\` + d.infPath)
				infs[d.infPath] = f
			}
			if f != nil {
				m = f.match(p.card.ids(), p.target)
			}
		}
		if m != nil {
			score = 100
		}
		if strings.HasPrefix(strings.ToUpper(d.hw), device) {
			score = 200
		}
		// Windows is done with this card.
		if p.h.dword(d.classKey, "NewDeviceInstall", 0) == 0 {
			score += 10
		}
		if score > bestScore {
			best, bestScore, bestMatch = i, score, m
		}
	}
	return list[best], bestMatch, bestScore >= 100
}

// findDriver looks for a driver for the card among all drivers Windows keeps,
// installed or not. It returns the driver's folder and the INF's name.
func (p *nicPrep) findDriver() (m *infMatch, folder, name string) {
	const store = `Windows\System32\DriverStore\FileRepository\`
	usable := func(folder, file string) *infMatch {
		f := p.inf(store + folder + `\` + file)
		if f == nil || !strings.EqualFold(f.expand(f.get("version", "ClassGuid")), netClass) {
			return nil
		}
		m := f.match(p.card.ids(), p.target)
		if m == nil {
			return nil
		}
		if s, ok := m.service(p.target); !ok || p.missing(store+folder, s.file) {
			return nil
		}
		return m
	}
	if p.db != nil {
		var second, secondName string
		h := p.db
		db := h.find(h.root(), "DriverDatabase")
		// Drivers without a second component are the safer choice here.
		for _, id := range p.card.ids() {
			for _, v := range h.values(h.find(db, `DeviceIds\`+id)) {
				if v.name == "" {
					continue
				}
				folder := h.text(h.find(db, `DriverInfFiles\`+v.name), "Active")
				file := h.text(h.find(db, `DriverPackages\`+folder), "")
				if folder == "" || file == "" {
					continue
				}
				c := usable(folder, file)
				if c != nil && !c.inf.needsAdapterCx() {
					return c, folder, v.name
				}
				if c != nil && m == nil {
					m, second, secondName = c, folder, v.name
				}
			}
		}
		return m, second, secondName
	}
	folders, err := p.src.names(store[:len(store)-1])
	if err != nil {
		return nil, "", ""
	}
	bestRank := 1 << 30
	for _, dir := range folders {
		file, _, ok := strings.Cut(strings.ToLower(dir), ".inf_")
		if !ok {
			continue
		}
		c := usable(dir, file+".inf")
		if c == nil {
			continue
		}
		for r, id := range p.card.ids() {
			if id == c.id && r < bestRank {
				m, folder, name, bestRank = c, dir, file+".inf", r
			}
		}
	}
	return m, folder, name
}

func (p *nicPrep) missing(dir, file string) bool {
	list, err := p.src.names(dir)
	if err != nil {
		return true
	}
	for _, n := range list {
		if strings.EqualFold(n, file) {
			return false
		}
	}
	return true
}

func foldReplace(s, old, new string) string {
	if old == "" || len(s) < len(old) || !strings.Contains(strings.ToLower(s), strings.ToLower(old)) {
		return s
	}
	return regexp.MustCompile("(?i)"+regexp.QuoteMeta(old)).ReplaceAllStringFunc(s, func(m string) string {
		if m != strings.ToUpper(m) && m == strings.ToLower(m) {
			return strings.ToLower(new)
		}
		return new
	})
}

func newGUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return strings.ToUpper(fmt.Sprintf("{%x-%x-%x-%x-%x}", b[:4], b[4:6], b[6:8], b[8:10], b[10:]))
}

// guidBytes is how Windows stores a GUID in binary data.
func guidBytes(g string) []byte {
	b, err := hex.DecodeString(strings.NewReplacer("{", "", "}", "", "-", "").Replace(g))
	if err != nil || len(b) != 16 {
		return nil
	}
	b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7] = b[3], b[2], b[1], b[0], b[5], b[4], b[7], b[6]
	return b
}

// luidBytes is the interface number (NET_LUID) of an Ethernet card.
func luidBytes(index uint32) []byte {
	return regLE.AppendUint64(nil, 6<<48|uint64(index&0xffffff)<<24)
}

// newLUID reserves a free interface number.
func (p *nicPrep) newLUID() uint32 {
	h := p.h
	var top uint32
	small := map[uint32]bool{}
	for _, c := range h.subkeys(p.classes()) {
		n := h.dword(c, "NetLuidIndex", 0)
		if h.dword(c, "*IfType", 6) != 6 {
			continue
		}
		if n > top {
			top = n
		}
		small[n] = true
	}
	for _, i := range h.subkeys(h.find(p.cs, `Control\NetworkSetup2\Interfaces`)) {
		if n := h.dword(h.find(i, "Kernel"), "NetLuidIndex", 0); n > top && n < 0xffff00 {
			top = n
		}
	}
	types := h.find(p.cs, `Services\NDIS\IfTypes\6`)
	bits, ok := h.value(types, "IfUsedNetLuidIndices")
	if !ok {
		if top < 0x8000 {
			top = 0x7fff
		}
		return top + 1
	}
	// NDIS refuses a card whose number is not reserved in this list. New
	// numbers go above those of the cards; 8 is an exception Windows makes.
	low := uint32(0)
	for n := range small {
		if n < 64 && n != 8 && n > low {
			low = n
		}
	}
	data := append([]byte(nil), bits.data...)
	for n := low + 1; ; n++ {
		for int(n/8) >= len(data) {
			data = append(data, 0)
		}
		if data[n/8]&(1<<(n%8)) == 0 && !small[n] {
			data[n/8] |= 1 << (n % 8)
			h.set(types, "IfUsedNetLuidIndices", bits.typ, data)
			return n
		}
	}
}

// known tells whether Windows has already set up the card at this position.
func (p *nicPrep) known(inst string, donors []nicDonor) bool {
	for _, d := range donors {
		if strings.EqualFold(d.hw, p.card.hardware()) && strings.EqualFold(d.inst, inst) {
			return p.h.dword(d.enum, "ConfigFlags", 0) == 0
		}
	}
	return false
}

// addService registers a driver that is on the disk but not in use, so that
// the Windows loader starts it.
func (p *nicPrep) addService(m *infMatch, folder, name string) (string, error) {
	s, ok := m.service(p.target)
	if !ok {
		return "", errors.New("the driver for this computer's network card could not be read")
	}
	h := p.h
	services := h.find(p.cs, "Services")
	k := h.find(services, s.name)
	if k == 0 {
		k = h.create(services, s.name, h.find(services, "NDIS"))
	}
	if h.text(k, "ImagePath") == "" {
		h.set(k, "ImagePath", regExpandSZ, regText(`\SystemRoot\System32\DriverStore\FileRepository\`+folder+`\`+s.file))
	}
	h.set(k, "Type", regDWORD, regDword(1))
	h.set(k, "ErrorControl", regDWORD, regDword(1))
	h.set(k, "Group", regSZ, regText("NDIS"))
	if d := m.inf.expand(m.inf.get(s.section, "DisplayName")); d != "" {
		h.set(k, "DisplayName", regSZ, regText(d))
	}
	if p.db != nil {
		h.set(k, "Owners", regMultiSZ, regMulti([]string{name}))
	}
	for _, r := range m.inf.addReg(s.section) {
		h.set(h.ensure(k, r.key), r.name, r.val.typ, r.val.data)
	}
	return s.name, nil
}

// bootService makes the Windows loader load the driver for a network boot.
func (p *nicPrep) bootService(name string, m *infMatch) error {
	k := p.h.find(p.cs, `Services\`+name)
	if name == "" || k == 0 {
		return errors.New("the driver service for this computer's network card is missing on the disk")
	}
	if p.h.dword(k, "Start", 4) > 3 {
		p.h.set(k, "Start", regDWORD, regDword(3))
	}
	p.h.set(k, "BootFlags", regDWORD, regDword(p.h.dword(k, "BootFlags", 0)|1))
	if cx := p.h.find(p.cs, `Services\NetAdapterCx`); cx != 0 && m != nil && m.inf.needsAdapterCx() {
		p.h.set(cx, "BootFlags", regDWORD, regDword(p.h.dword(cx, "BootFlags", 0)|1))
	}
	return nil
}

// applyInf replaces the copied card's driver settings by those of another
// driver, as Windows does when it installs one.
func (p *nicPrep) applyInf(class, enum regKey, m *infMatch, name, service string) {
	h, f := p.h, m.inf
	keep := map[string]bool{"netcfginstanceid": true, "netluidindex": true, "newdeviceinstall": true, "preinstalled": true,
		"deviceinstanceid": true, "installtimestamp": true, "networkinterfaceinstalltimestamp": true}
	for _, v := range h.values(class) {
		if !keep[strings.ToLower(v.name)] {
			h.removeValue(class, v.name)
		}
	}
	for _, s := range h.subkeys(class) {
		if n := h.name(s); !strings.EqualFold(n, "Linkage") {
			h.remove(class, n)
		}
	}
	section, ext := m.installSection(p.target)
	text := func(k regKey, n, s string) { h.set(k, n, regSZ, regText(s)) }
	number := func(n string, def int64) {
		v, err := strconv.ParseInt(f.expand(f.get(section, n)), 0, 64)
		if err != nil {
			v = def
		}
		h.set(class, n, regDWORD, regDword(uint32(v)))
	}
	number("Characteristics", 0x84)
	number("*IfType", 6)
	number("*MediaType", 0)
	number("*PhysicalMediaType", 14)
	if b := f.expand(f.get(section, "BusType")); b != "" {
		text(class, "BusType", b)
	}
	for _, r := range f.addReg(section) {
		h.set(h.ensure(class, r.key), r.name, r.val.typ, r.val.data)
	}
	if h.text(h.find(class, "Ndi"), "Service") == "" {
		text(h.ensure(class, "Ndi"), "Service", service)
	}
	for _, s := range h.subkeys(h.find(class, `Ndi\Params`)) {
		_, have := h.value(class, h.name(s))
		if d, ok := h.value(s, "Default"); ok && !have && d.text() != "" {
			text(class, h.name(s), d.text())
		}
	}
	date, version, _ := strings.Cut(f.expand(f.get("version", "DriverVer")), ",")
	date, version = strings.TrimSpace(date), strings.TrimSpace(version)
	provider := f.expand(f.get("version", "Provider"))
	text(class, "DriverDesc", m.desc)
	text(class, "ProviderName", provider)
	text(class, "DriverVersion", version)
	text(class, "InfPath", name)
	text(class, "InfSection", m.section)
	if ext != "" {
		text(class, "InfSectionExt", ext)
	}
	id := m.id
	if p.db == nil {
		id = strings.ToLower(id)
	}
	text(class, "MatchingDeviceId", id)
	text(class, "ComponentId", strings.ToLower(m.id))
	var when []byte
	if t, err := time.Parse("1/2/2006", date); err == nil {
		text(class, "DriverDate", t.Format("1-2-2006"))
		when = regLE.AppendUint64(nil, uint64(t.Unix()+11644473600)*10000000)
		h.set(class, "DriverDateData", regBinary, when)
	}

	text(enum, "Service", service)
	text(enum, "DeviceDesc", m.desc)
	text(enum, "Mfg", m.provider)
	h.removeValue(enum, "FriendlyName")
	props := h.find(enum, "Properties")
	const driver = `{a8b865dd-2e3d-4094-ad97-e593a70c75d6}`
	if p.db == nil {
		if props != 0 {
			h.remove(props, driver)
		}
		return
	}
	for id, s := range map[string]string{"0003": version, "0004": m.desc, "0005": name, "0006": m.section + ext, "0008": m.id, "0009": provider} {
		if k := h.find(props, driver+`\`+id); k != 0 {
			h.set(k, "", 0xffff0012, regText(s))
		}
	}
	if k := h.find(props, driver+`\0002`); k != 0 && when != nil {
		h.set(k, "", 0xffff0010, when)
	}
}

// add creates the records of one card.
func (p *nicPrep) add(d nicDonor, inst, title string, m *infMatch, name, service string) {
	h, card := p.h, p.card
	hw := card.hardware()
	classes, pci := p.classes(), h.find(p.cs, `Enum\PCI`)
	// What an earlier, unfinished attempt of Windows left.
	if k := h.find(pci, hw); k != 0 && h.find(k, inst) != 0 {
		h.remove(k, inst)
	}
	number := ""
	for i := 0; number == ""; i++ {
		if n := fmt.Sprintf("%04d", i); h.find(classes, n) == 0 {
			number = n
		}
	}
	guid, luid := newGUID(), p.newLUID()
	oldDev, _, _ := strings.Cut(d.hw, "&SUBSYS_")
	newDev, _, _ := strings.Cut(hw, "&SUBSYS_")
	pairs := [][2]string{{d.guid, guid}, {d.hw + `\` + d.inst, hw + `\` + inst}, {d.hw + "#" + d.inst, hw + "#" + inst},
		{netClass + `\` + d.class, netClass + `\` + number}}
	if !strings.EqualFold(oldDev, newDev) {
		pairs = append(pairs, [2]string{`pci\` + oldDev, `pci\` + newDev})
	}
	text := func(s string) string {
		for _, r := range pairs {
			if len(s) >= len(r[0]) {
				s = foldReplace(s, r[0], r[1])
			}
		}
		return s
	}
	same := func(b []byte) []byte { return b }
	edit := regEdit{text: text, bin: same}
	// The copied card's address, where Windows recorded it.
	setup := h.find(p.cs, `Control\NetworkSetup2\Interfaces\`+d.guid)
	oldMAC, _ := h.value(h.find(setup, "Kernel"), "PermanentAddress")
	binary := regEdit{text: text, bin: func(b []byte) []byte {
		b = bytes.ReplaceAll(b, guidBytes(d.guid), guidBytes(guid))
		b = bytes.ReplaceAll(b, luidBytes(d.luid), luidBytes(luid))
		if len(oldMAC.data) == 6 && !bytes.Equal(oldMAC.data, make([]byte, 6)) {
			b = bytes.ReplaceAll(b, oldMAC.data, p.mac)
		}
		return b
	}}

	class := h.clone(d.classKey, classes, number, edit)
	h.set(class, "NetLuidIndex", regDWORD, regDword(luid))
	if _, ok := h.value(class, "NewDeviceInstall"); ok || p.db == nil {
		h.set(class, "NewDeviceInstall", regDWORD, regDword(0))
	}

	enum := h.clone(d.enum, h.ensure(pci, hw), inst, edit)
	dev := `PCI\` + newDev
	ven := dev[:strings.Index(dev, "&")]
	h.set(enum, "HardwareID", regMultiSZ, regMulti([]string{`PCI\` + hw, `PCI\` + hw[:len(hw)-7], dev + "&CC_020000", dev + "&CC_0200"}))
	h.set(enum, "CompatibleIDs", regMultiSZ, regMulti([]string{fmt.Sprintf("%s&REV_%02X", dev, card.Rev), dev, ven + "&CC_020000", ven + "&CC_0200", ven, `PCI\CC_020000`, `PCI\CC_0200`}))
	h.set(enum, "ConfigFlags", regDWORD, regDword(0))
	slot, fn := card.devfn()>>3, card.devfn()&7
	where, _, _ := strings.Cut(h.text(enum, "LocationInformation"), ";")
	if where == "" {
		where = `@system32\drivers\pci.sys,#65536`
	}
	h.set(enum, "LocationInformation", regSZ, regText(fmt.Sprintf("%s;PCI bus %%1, device %%2, function %%3;(%d,%d,%d)", where, card.bus(), slot, fn)))
	if _, ok := h.value(enum, "Address"); ok {
		h.set(enum, "Address", regDWORD, regDword(uint32(slot)<<8|uint32(fn)))
	}
	if _, ok := h.value(enum, "UINumber"); ok {
		h.set(enum, "UINumber", regDWORD, regDword(uint32(slot)))
	}
	if k := h.find(enum, "LogConf"); k != 0 {
		for _, v := range h.values(k) {
			h.removeValue(k, v.name)
		}
	}
	if p.db == nil {
		h.set(h.ensure(enum, "Device Parameters"), "PreInstalled", regDWORD, regDword(1))
	}
	// Facts about the copied card's position and driver choice. Windows
	// writes them again when it finds the card.
	props := h.find(enum, "Properties")
	for _, x := range [][2]string{{`{83da6326-97a6-4088-9453-a1923f573b29}`, "0003"}, {`{83da6326-97a6-4088-9453-a1923f573b29}`, "0004"},
		{`{83da6326-97a6-4088-9453-a1923f573b29}`, "000A"}, {`{a45c254e-df1c-4efd-8020-67d146a850e0}`, "0025"},
		{`{540b947e-8b40-45bc-a8a2-6a0b894cbda2}`, "0007"}} {
		if k := h.find(props, x[0]); props != 0 && k != 0 && h.find(k, x[1]) != 0 {
			h.remove(k, x[1])
		}
	}

	desc := h.text(d.classKey, "DriverDesc")
	switch {
	case service != "":
		p.applyInf(class, enum, m, name, service)
		desc = m.desc
	case m != nil && !strings.EqualFold(m.section, d.infSection):
		h.set(class, "InfSection", regSZ, regText(m.section))
		h.set(class, "DriverDesc", regSZ, regText(m.desc))
		if k := h.find(props, `{a8b865dd-2e3d-4094-ad97-e593a70c75d6}\0006`); props != 0 && k != 0 {
			_, ext := m.installSection(p.target)
			h.set(k, "", 0xffff0012, regText(m.section+ext))
		}
		desc = m.desc
	}

	networks := h.find(p.cs, `Control\Network\`+netClass)
	net := h.clone(h.find(networks, d.guid), networks, guid, edit)
	h.set(h.ensure(net, "Connection"), "Name", regSZ, regText(title))

	for _, c := range h.subkeys(h.find(p.cs, `Control\DeviceClasses`)) {
		for _, i := range h.subkeys(c) {
			if n := h.name(i); strings.Contains(strings.ToLower(n), strings.ToLower(d.hw+"#"+d.inst)) {
				h.clone(i, c, text(n), edit)
			}
		}
	}

	if setup != 0 {
		// Here the hardware name also stands without the position.
		more := binary
		more.text = func(s string) string { return foldReplace(text(s), d.hw, hw) }
		to := h.clone(setup, h.find(p.cs, `Control\NetworkSetup2\Interfaces`), guid, more)
		if k := h.find(to, "Kernel"); k != 0 {
			h.set(k, "NetLuidIndex", regDWORD, regDword(luid))
			h.set(k, "IfAlias", regSZ, regText(title))
			h.set(k, "IfDescr", regSZ, regText(desc))
			for _, n := range []string{"CurrentAddress", "PermanentAddress"} {
				if v, ok := h.value(k, n); ok {
					h.set(k, n, v.typ, p.mac)
				}
			}
		}
		iface := h.find(to, `Properties\{a111f1f4-5923-47c0-9a68-d0bafb577901}`)
		for id, s := range map[string]string{"0010": title, "0012": desc, "0028": desc} {
			if k := h.find(iface, id); iface != 0 && k != 0 {
				h.set(k, "", 0xffff0012, regText(s))
			}
		}
		if iface != 0 && h.find(iface, "003e") != 0 {
			h.remove(iface, "003e") // position
		}
		if k := h.find(to, `Properties\{a111f1f0-5923-47c0-9a68-d0bafb577901}\000a`); k != 0 && service != "" {
			h.set(k, "", 0xffff0012, regText(service))
		}
	}

	// The network stack's own list. It holds the card's GUID and MAC address
	// in binary; Windows refuses a card whose record has another GUID.
	oldName, newName := hex.EncodeToString(luidBytes(d.luid)), hex.EncodeToString(luidBytes(luid))
	for _, module := range []string{`{eb004a00-9b1a-11d4-9123-0050047759bc}\7`, `{eb004a11-9b1a-11d4-9123-0050047759bc}\10`} {
		k := h.find(p.cs, `Control\Nsi\`+module)
		if k == 0 {
			continue
		}
		if v, ok := h.value(k, oldName); ok {
			b := bytes.ReplaceAll(append([]byte(nil), v.data...), guidBytes(d.guid), guidBytes(guid))
			if len(b) == 2312 { // Vista
				copy(b[1090:], p.mac)
				copy(b[1124:], p.mac)
			}
			h.set(k, newName, v.typ, b)
		}
	}

	low := strings.ToLower(d.guid)
	for _, s := range h.subkeys(h.find(p.cs, "Services")) {
		if strings.EqualFold(h.name(s), "NetBIOS") {
			continue // its LanaMap must have as many entries; Windows redoes both
		}
		if l := h.find(s, "Linkage"); l != 0 {
			for _, n := range []string{"Bind", "Route", "Export"} {
				v, ok := h.value(l, n)
				if !ok || v.typ != regMultiSZ || !strings.Contains(strings.ToLower(fromUTF16LE(v.data)), low) {
					continue
				}
				var list []string
				for _, x := range v.multi() {
					if strings.Contains(strings.ToLower(x), low) {
						list = append(list, text(x))
					}
					list = append(list, x)
				}
				h.set(l, n, v.typ, regMulti(list))
			}
		}
		var walk func(k regKey, depth int)
		walk = func(k regKey, depth int) {
			for _, c := range h.subkeys(k) {
				if n := h.name(c); strings.Contains(strings.ToLower(n), low) {
					h.clone(c, k, text(n), edit)
				} else if depth < 2 {
					walk(c, depth+1)
				}
			}
		}
		if k := h.find(s, "Parameters"); k != 0 {
			walk(k, 0)
		}
	}
	// A fixed address belongs to the copied card.
	if k := h.find(p.cs, `Services\Tcpip\Parameters\Interfaces\`+guid); k != 0 && h.dword(k, "EnableDHCP", 1) == 0 {
		h.set(k, "EnableDHCP", regDWORD, regDword(1))
		for _, n := range []string{"IPAddress", "SubnetMask", "DefaultGateway", "DefaultGatewayMetric", "NameServer"} {
			h.removeValue(k, n)
		}
	}
}

type nicResult struct {
	Card    string `json:"card"`
	Driver  string `json:"driver"`
	Added   int    `json:"added"`
	NewDrv  bool   `json:"newDriver"` // the driver was not in use before
	Windows string `json:"windows"`
}

// run edits the hive in memory.
func (p *nicPrep) run() (res nicResult, err error) {
	defer regGuard(&err)
	h := p.h
	p.cs = h.controlSet()
	p.target.server = !strings.EqualFold(h.text(h.find(p.cs, `Control\ProductOptions`), "ProductType"), "WinNT")
	res.Card = p.card.label()
	res.Windows = fmt.Sprintf("%d.%d.%d", p.target.major, p.target.minor, p.target.build)
	var roots []string
	for _, id := range []string{"PNP0A08", "PNP0A03"} {
		for _, k := range h.subkeys(h.find(p.cs, `Enum\ACPI\`+id)) {
			roots = append(roots, `ACPI\`+id+`\`+strings.ToUpper(h.name(k)))
		}
	}
	instances := p.card.instances(p.mac, p.card.pciRoots(roots))
	if len(instances) == 0 {
		return res, errors.New("the position of this computer's network card is not known yet; start the computer from Bootbeam again, then retry")
	}
	donors := p.donors()
	if len(donors) == 0 {
		return res, errors.New("Windows on this disk has no working network card to copy the settings from; start it once on a computer where it works")
	}
	var missing []string
	for _, i := range instances {
		if !p.known(i, donors) {
			missing = append(missing, i)
		}
	}
	d, m, shared := p.pickDonor(donors)
	service, name, driver := "", "", h.text(d.enum, "Service")
	if shared {
		if err := p.bootService(driver, m); err != nil {
			return res, err
		}
	} else {
		var folder string
		if m, folder, name = p.findDriver(); m == nil {
			return res, fmt.Errorf("Windows on this disk has no driver for this computer's network card (%04x:%04x); start the disk on a computer where it works, install the driver there and shut it down", p.card.Vendor, p.card.Device)
		}
		if service, err = p.addService(m, folder, name); err != nil {
			return res, err
		}
		if err := p.bootService(service, m); err != nil {
			return res, err
		}
		driver, res.NewDrv = service, true
	}
	if len(missing) == 0 {
		return res, errNICReady
	}
	res.Driver = driver
	for i, inst := range missing {
		title := "Bootbeam network"
		if i > 0 {
			title += " " + strconv.Itoa(i+1)
		}
		for n := i + 1; p.nameTaken(title); n++ {
			title = "Bootbeam network " + strconv.Itoa(n+1)
		}
		p.add(d, inst, title, m, name, service)
	}
	res.Added = len(missing)
	return res, nil
}

func (p *nicPrep) nameTaken(title string) bool {
	for _, k := range p.h.subkeys(p.h.find(p.cs, `Control\Network\`+netClass)) {
		if strings.EqualFold(p.h.text(p.h.find(k, "Connection"), "Name"), title) {
			return true
		}
	}
	return false
}

// windowsTarget reads the version and processor type from a system file.
func windowsTarget(src nicSource) (winTarget, error) {
	bad := errors.New("the Windows version on this disk could not be read")
	b, err := src.readFile(`Windows\System32\ntdll.dll`)
	if err != nil {
		return winTarget{}, fmt.Errorf("%w: %v", bad, err)
	}
	if len(b) < 0x40 || string(b[:2]) != "MZ" {
		return winTarget{}, bad
	}
	var t winTarget
	pe := int(regLE.Uint32(b[0x3c:]))
	if pe < 0 || pe+6 > len(b) {
		return t, bad
	}
	switch regLE.Uint16(b[pe+4:]) {
	case 0x14c:
		t.arch = "x86"
	case 0x8664:
		t.arch = "amd64"
	case 0xaa64:
		t.arch = "arm64"
	default:
		return t, bad
	}
	i := bytes.Index(b, []byte{0xbd, 0x04, 0xef, 0xfe, 0, 0, 1, 0})
	if i < 0 || i+16 > len(b) {
		return t, bad
	}
	t.minor, t.major, t.build = int(regLE.Uint16(b[i+8:])), int(regLE.Uint16(b[i+10:])), int(regLE.Uint16(b[i+14:]))
	return t, nil
}

// prepareWindowsNIC adds a computer's network card to the Windows on a disk.
func prepareWindowsNIC(d ntfsDisk, card nicCard, mac []byte) (nicResult, error) {
	const config = `Windows\System32\config\`
	v, err := openWindowsVolume(d)
	if err != nil {
		return nicResult{}, err
	}
	unclean := v.checkClean()
	if unclean != nil && !errors.Is(unclean, errNTFSUnclean) {
		return nicResult{}, unclean
	}
	p := &nicPrep{src: v, card: card, mac: mac}
	if p.target, err = windowsTarget(v); err != nil {
		return nicResult{}, err
	}
	if p.target.major < 6 {
		return nicResult{}, errors.New("this works with Windows Vista and later only")
	}
	if p.target.arch == "arm64" {
		return nicResult{}, errors.New("this does not work with Windows on ARM yet")
	}
	b, err := v.readFile(config + "SYSTEM")
	if err != nil {
		return nicResult{}, err
	}
	if p.h, err = openRegHive(b); err != nil {
		return nicResult{}, err
	}
	if b, err := v.readFile(config + "DRIVERS"); err == nil {
		if p.db, err = openRegHive(b); err != nil {
			return nicResult{}, err
		}
	} else if p.target.major > 6 || p.target.minor > 1 {
		return nicResult{}, err
	}
	res, err := p.run()
	if err != nil {
		return res, err
	}
	hive := p.h.bytes()
	if ok, err := v.overwriteFile(config+"SYSTEM", hive); ok || err != nil {
		return res, err
	}
	if unclean != nil {
		return res, unclean
	}
	return res, v.replaceFile(config+"SYSTEM", hive)
}

// hDiskPrepare is the "Prepare for this computer" button. It changes only the
// computer's overlay, which is created when there is none.
func (a *App) hDiskPrepare(w http.ResponseWriter, r *http.Request, diskID, macValue string) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	mac, ok := normalizeOverlayMAC(macValue)
	if !ok {
		http.Error(w, "invalid client MAC address", http.StatusBadRequest)
		return
	}
	raw, err := hex.DecodeString(mac)
	if err != nil || len(raw) != 6 {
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
	known := a.st.Cards[net.HardwareAddr(raw).String()]
	if known == nil {
		a.mu.Unlock()
		http.Error(w, "Bootbeam does not know this computer's network card yet. Start the computer from Bootbeam once, up to the boot menu, then try again.", http.StatusConflict)
		return
	}
	card, path, size := *known, disk.Path, disk.Size
	a.cowMu.Lock()
	problem := ""
	if a.cowBusy[diskID] {
		problem = "another overlay update is already running for this disk"
	} else if a.diskOverlayRefsLocked(diskID) {
		problem = "shut down the computers using this disk first"
	}
	if problem != "" {
		a.cowMu.Unlock()
		a.mu.Unlock()
		http.Error(w, problem, http.StatusConflict)
		return
	}
	if a.cowBusy == nil {
		a.cowBusy = map[string]bool{}
	}
	a.cowBusy[diskID] = true
	a.cowMu.Unlock()
	a.mu.Unlock()
	defer func() {
		a.cowMu.Lock()
		delete(a.cowBusy, diskID)
		a.cowMu.Unlock()
		a.notify()
	}()

	dir, safe := diskOverlayDir(a.dir, diskID)
	if !safe {
		http.Error(w, "invalid disk identifier", http.StatusInternalServerError)
		return
	}
	res, err := prepareOverlay(path, filepath.Join(dir, mac+".cow"), size, card, raw)
	switch {
	case errors.Is(err, errNICReady):
		writeJSON(w, map[string]any{"ready": true, "card": res.Card})
	case err != nil:
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		writeJSON(w, res)
	}
}

// prepareOverlay works on a copy of the overlay's changes in memory first, so
// that a failure leaves the overlay as it was.
func prepareOverlay(base, overlay string, size int64, card nicCard, mac []byte) (nicResult, error) {
	_, statErr := os.Stat(overlay)
	fresh := os.IsNotExist(statErr)
	cow, err := openCOWDisk(base, overlay, size)
	if err != nil {
		return nicResult{}, err
	}
	buf := &bufferedDisk{d: cow, sectors: map[int64][]byte{}}
	res, err := prepareWindowsNIC(buf, card, mac)
	if err == nil {
		err = buf.flush()
	}
	if err == nil {
		err = cow.Sync()
	}
	if cerr := cow.Close(); err == nil {
		err = cerr
	}
	if err != nil && fresh {
		os.Remove(overlay)
	}
	if errors.Is(err, errNTFSUnclean) && !fresh {
		err = errors.New("this computer's own copy of Windows was not shut down normally. Discard its overlay (its changes are lost), then prepare it again")
	}
	return res, err
}

// bufferedDisk holds writes back until everything has succeeded.
type bufferedDisk struct {
	d       ntfsDisk
	sectors map[int64][]byte
	order   []int64
}

const bufferedSector = 4096

func (b *bufferedDisk) ReadAt(p []byte, off int64) (int, error) {
	n, err := b.d.ReadAt(p, off)
	for s := off / bufferedSector; s*bufferedSector < off+int64(n); s++ {
		if data, ok := b.sectors[s]; ok {
			start := s * bufferedSector
			if start >= off {
				copy(p[start-off:n], data)
			} else {
				copy(p[:n], data[off-start:])
			}
		}
	}
	return n, err
}

func (b *bufferedDisk) WriteAt(p []byte, off int64) (int, error) {
	done := 0
	for done < len(p) {
		s := (off + int64(done)) / bufferedSector
		at := int(off + int64(done) - s*bufferedSector)
		data, ok := b.sectors[s]
		if !ok {
			data = make([]byte, bufferedSector)
			if _, err := b.d.ReadAt(data, s*bufferedSector); err != nil {
				return done, err
			}
			b.sectors[s] = data
			b.order = append(b.order, s)
		}
		done += copy(data[at:], p[done:])
	}
	return done, nil
}

func (b *bufferedDisk) flush() error {
	for _, s := range b.order {
		if _, err := b.d.WriteAt(b.sectors[s], s*bufferedSector); err != nil {
			return err
		}
	}
	return nil
}
