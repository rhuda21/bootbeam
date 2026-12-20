package main

import (
	"encoding/binary"
	"net"
	"testing"
)

func TestParseCmdline(t *testing.T) {
	m := parseCmdline("root=fstab bootbeam.nfsroot=10.0.0.1:/ab12 bootbeam.ip=10.0.0.9 bootbeam.gw= quiet bootbeam.mac=aa:bb:cc:dd:ee:ff")
	if m["bootbeam.nfsroot"] != "10.0.0.1:/ab12" || m["bootbeam.ip"] != "10.0.0.9" || m["bootbeam.mac"] != "aa:bb:cc:dd:ee:ff" {
		t.Fatalf("%v", m)
	}
	if v, ok := m["bootbeam.gw"]; !ok || v != "" {
		t.Fatalf("empty value: %q %v", v, ok)
	}
	if _, ok := m["quiet"]; !ok {
		t.Fatal("bare word lost")
	}
}

func TestIfreqAndRoute(t *testing.T) {
	b := ifreqAddr("ens3", net.ParseIP("192.168.1.20"))
	if len(b) != 40 || string(b[:4]) != "ens3" || b[4] != 0 {
		t.Fatalf("name %q", b[:16])
	}
	if binary.LittleEndian.Uint16(b[16:]) != 2 || !net.IP(b[20:24]).Equal(net.ParseIP("192.168.1.20")) {
		t.Fatalf("address %v", b[16:24])
	}
	r := rtentryGateway(net.ParseIP("192.168.1.1"))
	if len(r) < 120 || binary.LittleEndian.Uint16(r[24:]) != 2 || !net.IP(r[28:32]).Equal(net.ParseIP("192.168.1.1")) {
		t.Fatal("gateway slot")
	}
	if binary.LittleEndian.Uint16(r[56:]) != 3 {
		t.Fatalf("flags %d", binary.LittleEndian.Uint16(r[56:]))
	}
}

func TestLoopConfig(t *testing.T) {
	b := loopConfigBytes(7, 2048, ".bootbeam-image.iso")
	if len(b) != 304 || binary.LittleEndian.Uint32(b[0:]) != 7 || binary.LittleEndian.Uint32(b[4:]) != 2048 {
		t.Fatal("header")
	}
	if binary.LittleEndian.Uint32(b[8+52:]) != 1 { // LO_FLAGS_READ_ONLY
		t.Fatal("read-only flag")
	}
	if string(b[8+56:8+56+19]) != ".bootbeam-image.iso" {
		t.Fatal("file name")
	}
}
