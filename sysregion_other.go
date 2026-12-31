//go:build !windows

package main

import (
	"os"
	"strings"
)

// currentRegion knows only the locale here: Windows answer files need Windows
// names for the keyboard and the time zone.
func currentRegion() systemRegion {
	for _, k := range []string{"LC_ALL", "LANG"} {
		v := os.Getenv(k)
		if i := strings.IndexAny(v, ".@"); i >= 0 {
			v = v[:i]
		}
		if len(v) >= 5 && v[2] == '_' {
			return systemRegion{Locale: strings.ReplaceAll(v, "_", "-")}
		}
	}
	return systemRegion{}
}
