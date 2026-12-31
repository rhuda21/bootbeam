package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLinuxInstallToAssignedDisk(t *testing.T) {
	const mac = "52:54:00:00:00:01"
	fedora := &Image{ID: "fed", Name: "Fedora", Mode: "linux", Kernel: "images/pxeboot/vmlinuz",
		Args: "inst.repo={FILES} ip=dhcp", NFSArgs: anacondaNFSArgs,
		LinuxAuto: &LinuxUnattend{On: true, Password: "pw"}}
	live := &Image{ID: "live", Name: "Fedora Live", Mode: "linux", Kernel: "images/pxeboot/vmlinuz", Args: "root=live:{ISO}"}
	disk := &Disk{ID: "disk1", Name: "Disk", Path: "x.vhd", Attached: true}
	a := newWindowsTestApp(t, fedora)
	a.st.Images = append(a.st.Images, live)
	a.st.Disks = []*Disk{disk}
	a.iscsiAddr = ":3260"

	boot := func(id string) string {
		a.st.BootOne = map[string]string{mac: id}
		req := httptest.NewRequest(http.MethodGet, "http://10.0.0.1:8080/menu.ipxe?mac="+mac, nil)
		rec := httptest.NewRecorder()
		a.hMenu(rec, req)
		return rec.Body.String()
	}
	const hook = "sanhook --drive 0x80 iscsi:10.0.0.1::::iqn.2026-12.com.bootbeam:disk1:mac-525400000001"

	for _, nfs := range []bool{false, true} {
		a.nfsActive = nfs
		a.st.DiskAssignments = nil
		if s := boot("fed"); strings.Contains(s, "sanhook") || strings.Contains(s, "iscsi") {
			t.Fatalf("no assigned disk, but the script mentions one:\n%s", s)
		}
		a.st.DiskAssignments = map[string]string{mac: "disk1"}
		s := boot("fed")
		if h, k := strings.Index(s, hook), strings.Index(s, "\nkernel "); h < 0 || k < h {
			t.Fatalf("the disk is not attached before the kernel:\n%s", s)
		}
		if !strings.Contains(s, " rd.iscsi.firmware=1") || !strings.Contains(s, "ks.cfg?disk=iscsi") {
			t.Fatalf("installer options missing:\n%s", s)
		}
	}
	if s := boot("live"); strings.Contains(s, "sanhook") {
		t.Fatalf("a live system got the disk:\n%s", s)
	}
	if strings.Contains(fedora.Args+fedora.NFSArgs, "iscsi") || fedora.sanDisk {
		t.Fatal("the saved image was changed")
	}

	ks := func(q string) string {
		rec := httptest.NewRecorder()
		a.hAuto(rec, httptest.NewRequest(http.MethodGet, "/auto/fed/ks.cfg"+q, nil))
		return rec.Body.String()
	}
	if s := ks(""); !strings.Contains(s, "ignoredisk --only-use=sda\n") || strings.Contains(s, "%include") {
		t.Fatalf("normal kickstart changed:\n%s", s)
	}
	if s := ks("?disk=iscsi"); !strings.Contains(s, "%include /tmp/bootbeam-disk.ks") || strings.Contains(s, "=sda") {
		t.Fatalf("the kickstart could touch a local disk:\n%s", s)
	}
}
