package main

import "testing"

func TestRenameLegacy(t *testing.T) {
	old := "easy" + "pxe"
	in := "boot=casper rdinit=/" + old + "-init " + old + ".agentkey=abc"
	want := "boot=casper rdinit=/bootbeam-init bootbeam.agentkey=abc"
	if got := renameLegacy(in); got != want {
		t.Fatalf("got %q", got)
	}
	if got := renameLegacy("Boots from easy" + "PXE's share"); got != "Boots from Bootbeam's share" {
		t.Fatalf("got %q", got)
	}
	if renameLegacy("plain") != "plain" || renameLegacy("bootbeam.x") != "bootbeam.x" {
		t.Fatal("changed text it should leave alone")
	}
}
