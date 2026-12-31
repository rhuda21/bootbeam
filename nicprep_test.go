package main

import (
	"bytes"
	"encoding/hex"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// configSpace builds PCI configuration space the way iPXE prints it.
func configSpace(edit func(b []byte)) string {
	b := make([]byte, 255)
	edit(b)
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
	return hex.EncodeToString(b)
}

func e1000Space() string {
	return configSpace(func(b []byte) {
		copy(b, []byte{0x86, 0x80, 0x0f, 0x10})
		b[8], b[11] = 1, 2
		copy(b[44:], []byte{0xad, 0x15, 0x50, 0x07})
	})
}

func bridgeSpace() string {
	return configSpace(func(b []byte) {
		copy(b, []byte{0xad, 0x15, 0x90, 0x07})
		b[6], b[8], b[11], b[10], b[14], b[25], b[52] = 0x10, 2, 6, 4, 1, 2, 64
		copy(b[64:], []byte{0x0d, 0, 0, 0, 0xad, 0x15, 0x90, 0x07})
	})
}

// The names below were given by Windows itself.
func TestWindowsDeviceNames(t *testing.T) {
	for parent, want := range map[string]string{
		`ACPI\PNP0A03\0`:           "3&267a616a&0",
		`ACPI\PNP0A08\0`:           "3&11583659&0",
		`ACPI\PNP0A03\2&daba3ff&0`: "3&61aaa01&0",
		`ACPI\PNP0A03\2&daba3ff&2`: "3&2b8e0b4b&0",
	} {
		if got := winParentPrefix(3, parent); got != want {
			t.Errorf("%s: got %s, want %s", parent, got, want)
		}
	}
	card, ok := parsePCIConfig(2<<8|1<<3, e1000Space())
	if !ok || card.hardware() != "VEN_8086&DEV_100F&SUBSYS_075015AD&REV_01" || card.Class != 0x020000 {
		t.Fatalf("card: %v %+v", ok, card)
	}
	bridge, ok := parsePCIConfig(0x88, bridgeSpace())
	if !ok || bridge.hardware() != "VEN_15AD&DEV_0790&SUBSYS_079015AD&REV_02" || bridge.Secondary != 2 {
		t.Fatalf("bridge: %v %+v", ok, bridge)
	}
	c := nicCard{pciFunc: card, Bridges: []pciFunc{bridge}}
	got := c.instances(nil, []string{`ACPI\PNP0A03\2&DABA3FF&2`})
	if len(got) != 1 || got[0] != "4&3ad87e0a&0&0888" {
		t.Fatalf("behind a bridge: %v", got)
	}
	if got := (nicCard{pciFunc: card}).instances(nil, []string{`ACPI\PNP0A03\0`}); len(got) != 0 {
		t.Fatalf("an unknown position gave %v", got)
	}
	c = nicCard{pciFunc: pciFunc{Vendor: 0x10ec, PCIe: true}}
	if got := c.instances([]byte{0x74, 0x56, 0x3c, 0xbd, 0x81, 0x81}, nil); len(got) != 1 || got[0] != "8181BD3C5674000000" {
		t.Fatalf("serial number: %v", got)
	}
}

func TestNICReport(t *testing.T) {
	a := &App{dir: t.TempDir(), subs: map[chan struct{}]bool{}}
	get := func(q url.Values) string {
		w := httptest.NewRecorder()
		a.hNIC(w, httptest.NewRequest("GET", "/nic.ipxe?"+q.Encode(), nil))
		if !strings.HasPrefix(w.Body.String(), "#!ipxe\n") {
			t.Fatalf("not a script: %q", w.Body)
		}
		return w.Body.String()
	}
	mac := "00:0c:29:9d:b7:58"
	if s := get(url.Values{"mac": {mac}, "loc": {"520"}, "cfg": {""}}); s != "#!ipxe\n" || len(a.st.Cards) != 0 {
		t.Fatalf("an empty report gave %q", s)
	}
	// iPXE's uint32 formatter sends the PCI location in hexadecimal.
	first := url.Values{"mac": {mac}, "loc": {"0x208"}, "maker": {"VMware, Inc."}, "cfg": {e1000Space()}}
	if s := get(first); !strings.Contains(s, "part=bridge") {
		t.Fatalf("bridges are not asked for: %q", s)
	}
	get(url.Values{"mac": {mac}, "part": {"bridge"}, "loc": {"136"}, "cfg": {bridgeSpace()}})
	get(url.Values{"mac": {mac}, "part": {"done"}, "loc": {"0"}})
	c := a.st.Cards[mac]
	if c == nil || !c.Scanned || len(c.Bridges) != 1 || c.Maker != "VMware, Inc." {
		t.Fatalf("stored %+v", c)
	}
	if s := get(first); s != "#!ipxe\n" || a.st.Cards[mac] != c {
		t.Fatalf("a known card is searched again: %q", s)
	}
}

const testInf = `
[Version]
ClassGuid = {4d36e972-e325-11ce-bfc1-08002be10318}
DriverVer = 03/23/2010,8.4.13.0
[Manufacturer]
%Maker% = Maker, NTx86, NTamd64, NTamd64.10.0, NTamd64.10.0...22000
[Maker]
%Card% = Old, PCI\VEN_8086&DEV_100E
[Maker.NTx86]
%Card% = Small, PCI\VEN_8086&DEV_100E ; comment
[Maker.NTamd64]
%Card% = Seven, PCI\VEN_8086&DEV_100E
[Maker.NTamd64.10.0]
%Card% = Ten, PCI\VEN_8086&DEV_100E
%Card% = TenExact, PCI\VEN_8086&DEV_100E&SUBSYS_001E8086
[Maker.NTamd64.10.0...22000]
%Card% = Eleven, PCI\VEN_8086&DEV_100E
[Ten.NTamd64]
AddReg = Ten.reg
[Ten.NTamd64.Services]
AddService = Card, 2, Card.Service, Card.Log
[Card.Service]
ServiceBinary = %12%\card.sys
[Ten.reg]
HKR, Ndi\Params\*Speed, default, 0, "0"
HKR,, Mode, 0x00010001, 0x10
HKR,, List, 0x00010000, a, "b,c"
[Strings]
Maker = "The Maker"
Card = "The Card"
`

func TestWinInf(t *testing.T) {
	f := parseWinInf([]byte(strings.ReplaceAll(testInf, "\n", "\r\n")))
	general := []string{`PCI\VEN_8086&DEV_100E`}
	for _, c := range []struct {
		t    winTarget
		want string
	}{
		{winTarget{arch: "x86", major: 6}, "Small"},
		{winTarget{arch: "amd64", major: 6, minor: 1, build: 7601}, "Seven"},
		{winTarget{arch: "amd64", major: 10, build: 19041}, "Ten"},
		{winTarget{arch: "amd64", major: 10, build: 26100}, "Eleven"},
	} {
		m := f.match(general, c.t)
		if m == nil || m.section != c.want || m.desc != "The Card" || m.provider != "The Maker" {
			t.Errorf("%+v: %+v", c.t, m)
		}
	}
	ten := winTarget{arch: "amd64", major: 10, build: 19041}
	if m := f.match([]string{`PCI\VEN_8086&DEV_100E&SUBSYS_001E8086`, general[0]}, ten); m == nil || m.section != "TenExact" {
		t.Errorf("exact match: %+v", m)
	}
	if m := f.match([]string{`PCI\VEN_8086&DEV_1000`}, ten); m != nil {
		t.Errorf("a foreign card matched %+v", m)
	}
	m := f.match(general, ten)
	if s, ok := m.service(ten); !ok || s.name != "Card" || s.file != "card.sys" {
		t.Errorf("service %+v", s)
	}
	section, _ := m.installSection(ten)
	regs := f.addReg(section)
	if len(regs) != 3 || regs[0].key != `Ndi\Params\*Speed` || regs[1].val.typ != regDWORD || regs[1].val.data[0] != 0x10 ||
		strings.Join(regs[2].val.multi(), "|") != "a|b,c" {
		t.Errorf("registry lines %+v", regs)
	}
}

func TestCardRecordBytes(t *testing.T) {
	if got := hex.EncodeToString(luidBytes(1)); got != "0000000100000600" {
		t.Error(got)
	}
	if got := hex.EncodeToString(luidBytes(0x8002)); got != "0000000280000600" {
		t.Error(got)
	}
	if got := hex.EncodeToString(guidBytes("{D9E5ADF9-9DFE-4269-8E20-DBAF5B319A62}")); got != "f9ade5d9fe9d69428e20dbaf5b319a62" {
		t.Error(got)
	}
}

type memDisk []byte

func (m memDisk) ReadAt(p []byte, off int64) (int, error)  { return copy(p, m[off:]), nil }
func (m memDisk) WriteAt(p []byte, off int64) (int, error) { return copy(m[off:], p), nil }

func TestBufferedDisk(t *testing.T) {
	disk := memDisk(bytes.Repeat([]byte{1}, 5*bufferedSector))
	b := &bufferedDisk{d: disk, sectors: map[int64][]byte{}}
	want := append([]byte(nil), disk...)
	for _, off := range []int{100, bufferedSector - 10, 3*bufferedSector + 7} {
		data := bytes.Repeat([]byte{byte(off)}, bufferedSector+50)
		copy(want[off:], data)
		if _, err := b.WriteAt(data, int64(off)); err != nil {
			t.Fatal(err)
		}
	}
	got := make([]byte, len(want)-60)
	b.ReadAt(got, 30)
	if !bytes.Equal(got, want[30:len(want)-30]) {
		t.Error("held-back writes are not read back")
	}
	if bytes.Equal(disk, want) {
		t.Error("the disk changed before flush")
	}
	if err := b.flush(); err != nil || !bytes.Equal(disk, want) {
		t.Error("flush did not write everything")
	}
}
