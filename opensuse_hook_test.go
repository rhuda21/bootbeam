package main

import (
	"bytes"
	"testing"
)

func TestSuseHookArchive(t *testing.T) {
	b := suseHookArchive()
	for _, want := range []string{
		"var/lib/dracut/hooks/pre-udev/31-bootbeam-live-genrules.sh",
		"usr/sbin/bootbeam-live-root",
		"mountCompressedContainerFromIso",
		"bootbeam.nfsroot=",
		"TRAILER!!!",
	} {
		if !bytes.Contains(b, []byte(want)) {
			t.Fatalf("%q missing from the archive", want)
		}
	}
}
