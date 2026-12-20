package main

import (
	"strings"
	"testing"
)

func TestOpenSUSELiveArgs(t *testing.T) {
	for _, w := range []string{"root=live:{ISO}", "rd.neednet=1", "ip=dhcp", "rd.kiwi.live.curl_options=--retry,90,--retry-all-errors"} {
		if !strings.Contains(openSUSELiveArgs, w) {
			t.Fatalf("%q missing", w)
		}
	}
}
