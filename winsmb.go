package main

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Windows-sharing mode serves Windows install media through this computer's
// own SMB server instead of Bootbeam's built-in one. Bootbeam mounts each ISO,
// creates a read-only Windows share for it, and manages a local account that
// WinPE uses to connect.

// winShareState caches what was created for one image.
type winShareState struct {
	share   string // \\host\Bootbeam-xxxx
	host    string // address used in share
	iso     string // image path, for cleanup
	drive   string // "E:"
	mounted bool   // Bootbeam mounted the ISO itself
	err     string
	at      time.Time
}

// winSMBShareName is the Windows share created for an image.
func winSMBShareName(id string) string {
	return "Bootbeam-" + id
}

// psQuote wraps a value in a PowerShell single-quoted string.
func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// parseMountOutput reads the last line PowerShell printed ("E: new" or
// "F: existing") and returns the drive letter and whether this run mounted the
// ISO.
func parseMountOutput(out string) (string, bool, error) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return "", false, fmt.Errorf("unexpected mount output %q", line)
		}
		drive := strings.TrimSuffix(fields[0], `\`)
		if len(drive) != 2 || drive[1] != ':' ||
			!((drive[0] >= 'A' && drive[0] <= 'Z') || (drive[0] >= 'a' && drive[0] <= 'z')) {
			return "", false, fmt.Errorf("unexpected mount output %q", line)
		}
		return drive, fields[1] == "new", nil
	}
	return "", false, errors.New("PowerShell returned no mount information")
}
