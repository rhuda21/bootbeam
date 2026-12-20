package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMisoImagesGetStableInterfaceNames(t *testing.T) {
	dir := t.TempDir()
	st := `{"images":[
	 {"id":"m","name":"Manjaro","mode":"linux","args":"misobasedir=manjaro arch=x86_64 miso_http_srv=http://x/ ip=dhcp","nfsArgs":"misobasedir=manjaro arch=x86_64 copytoram=n miso_nfs_srv=1.2.3.4:/e ip=dhcp"},
	 {"id":"d","name":"Done","mode":"linux","args":"miso_http_srv=http://x/ ip=dhcp net.ifnames=0"},
	 {"id":"a","name":"Arch","mode":"linux","nfsArgs":"archisobasedir=arch archiso_nfs_srv=1.2.3.4:/e copytoram=n ip=dhcp checksum=n"},
	 {"id":"u","name":"Ubuntu","mode":"linux","args":"boot=casper ip=dhcp"}]}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(st), 0o644); err != nil {
		t.Fatal(err)
	}
	a, err := newApp(dir, "8080")
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]*Image{}
	for _, im := range a.st.Images {
		by[im.ID] = im
	}
	for _, v := range []string{by["m"].Args, by["m"].NFSArgs} {
		if !strings.Contains(v, " ip=:::::eth0:dhcp ") && !strings.Contains(v, " ip=:::::eth0:dhcp") || strings.Contains(v, "ip=dhcp") {
			t.Errorf("ip= not rewritten: %q", v)
		}
	}
	if !strings.HasSuffix(by["m"].Args, " net.ifnames=0") || !strings.HasSuffix(by["m"].NFSArgs, " net.ifnames=0") {
		t.Errorf("Miso args not updated: %q / %q", by["m"].Args, by["m"].NFSArgs)
	}
	if v := by["a"].NFSArgs; !strings.Contains(v, "ip=:::::eth0:dhcp") || !strings.Contains(v, "net.ifnames=0") || strings.Contains(v, "ip=dhcp") {
		t.Errorf("archiso args not updated: %q", v)
	}
	if strings.Contains(by["u"].Args, "eth0") {
		t.Errorf("non-Miso ip= changed: %q", by["u"].Args)
	}
	if strings.Count(by["d"].Args, "net.ifnames") != 1 {
		t.Errorf("already-updated args changed: %q", by["d"].Args)
	}
	if strings.Contains(by["u"].Args, "net.ifnames") {
		t.Errorf("non-Miso image changed: %q", by["u"].Args)
	}
	// running the migration again must not stack the option
	b, _ := newApp(dir, "8080")
	for _, im := range b.st.Images {
		if im.ID == "m" && strings.Count(im.Args, "net.ifnames") != 1 {
			t.Errorf("option repeated: %q", im.Args)
		}
	}
}
