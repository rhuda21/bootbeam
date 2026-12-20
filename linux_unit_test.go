package main

import (
	"encoding/base64"
	"net/http/httptest"
	"strings"
	"testing"
)

func unitFrom(t *testing.T, args string) string {
	t.Helper()
	const pre = "systemd.set_credential_binary=systemd.extra-unit." + agentUnitName + ":"
	i := strings.Index(args, pre)
	if i < 0 {
		t.Fatalf("no credential in %q", args)
	}
	enc := strings.Fields(args[i+len(pre):])[0]
	b, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSystemdAgentArgs(t *testing.T) {
	got := addSystemdAgent("root=live ip=dhcp", "http://192.168.50.1:8080", "abc123", "img1")
	u := unitFrom(t, got)
	for _, want := range []string{"/linuxagent?arch=$A", "-key abc123", "-image img1", "-server http://192.168.50.1:8080", "ConditionPathExists=!/etc/initrd-release", "Restart=always"} {
		if !strings.Contains(u, want) {
			t.Errorf("unit lacks %q:\n%s", want, u)
		}
	}
	if !strings.HasSuffix(got, "systemd.wants="+agentUnitName) {
		t.Errorf("wants missing: %q", got)
	}
	if again := addSystemdAgent(got, "http://192.168.50.1:8080", "abc123", "img1"); again != got {
		t.Error("arguments added twice")
	}
	if s := addSystemdAgent("a b --- c", "http://h:1", "k", "i"); !strings.HasSuffix(s, " --- c") {
		t.Errorf("must stay before ---: %q", s)
	}
	if addSystemdAgent("x", "http://h:1", "", "i") != "x" || addSystemdAgent("x", "http://h:1'", "k", "i") != "x" {
		t.Error("unsafe or missing values must leave the arguments alone")
	}
	if long := strings.Repeat("a", 1700); addSystemdAgent(long, "http://h:1", "k", "i") != long {
		t.Error("an over-long command line must be left alone")
	}
}

func TestMenuGivesHelperToOtherLinux(t *testing.T) {
	a := &App{dir: t.TempDir(), httpPort: "8080", subs: map[chan struct{}]bool{}, smbActive: true}
	a.st.Config.AgentKey = "k3y"
	a.st.Images = []*Image{
		{ID: "f", Name: "Fedora", Mode: "linux", Kernel: "images/pxeboot/vmlinuz", Initrds: []string{"images/pxeboot/initrd.img"}, Args: "root=live:http://x/LiveOS/squashfs.img rd.live.image"},
		{ID: "u", Name: "Ubuntu", Mode: "linux", Kernel: casperKernel, Initrds: []string{"casper/initrd"}, Args: "boot=casper ip=dhcp"},
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "http://192.168.10.1:8080/menu.ipxe?mac=aa:bb:cc:dd:ee:ff", nil)
	r.RemoteAddr = "192.168.10.50:40000"
	a.hMenu(w, r)
	m := w.Body.String()
	var fed, ubu string
	for _, l := range strings.Split(m, "\n") {
		if strings.HasPrefix(l, "kernel ") && strings.Contains(l, "/f/f/") {
			fed = l
		}
		if strings.HasPrefix(l, "kernel ") && strings.Contains(l, "/f/u/") {
			ubu = l
		}
	}
	if fed == "" || !strings.Contains(fed, "systemd.wants="+agentUnitName) {
		t.Errorf("Fedora-style image got no systemd helper: %q", fed)
	}
	if ubu != "" && strings.Contains(ubu, "systemd.wants=") {
		t.Errorf("casper image must use its own hook: %q", ubu)
	}
}
