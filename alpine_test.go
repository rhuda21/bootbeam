package main

import (
	"strings"
	"testing"
)

func TestAlpineArgs(t *testing.T) {
	l := alpineLayout{flavor: "lts", modloop: "boot/modloop-lts"}
	got := l.args()
	for _, want := range []string{"ip=dhcp", "alpine_repo={FILES}apks", "modloop={FILES}boot/modloop-lts", "modules=loop,squashfs"} {
		if !strings.Contains(got, want) {
			t.Fatalf("%q missing from %q", want, got)
		}
	}
}

func TestAlpineVersionRE(t *testing.T) {
	for in, want := range map[string]string{"3.25.1": "3.25.1", "Alpine 3.25 x86_64": "3.25", "edge": ""} {
		if got := alpineVersionRE.FindString(in); got != want {
			t.Fatalf("%q: got %q want %q", in, got, want)
		}
	}
}
