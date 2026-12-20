package main

import (
	"encoding/base64"
	"regexp"
	"strings"
)

// Linux live systems that boot without casper or live-boot (Fedora, Arch Linux,
// Manjaro, openSUSE ...) have no initramfs-tools hook we could add the remote
// helper to. They all run systemd though, and systemd 256 and newer can be
// handed a whole unit file on the kernel command line:
//
//	systemd.set_credential_binary=systemd.extra-unit.<name>:<base64 unit file>
//	systemd.wants=<name>
//
// so no initramfs has to be changed at all. The unit downloads the helper from
// Bootbeam into /run when the live system starts and runs it. Older systemd, or
// a system without systemd, simply ignores both options.

const agentUnitName = "bootbeam-agent.service"

var agentArgSafe = regexp.MustCompile(`^[A-Za-z0-9._:/\[\]-]+$`)

// maxCmdline is kept well below the 2048 byte limit of the x86 kernel command
// line: a longer line would be cut off silently and break the boot.
const maxCmdline = 1800

// systemdAgentArgs returns the extra kernel arguments (with a leading space)
// or "" when they cannot be used safely.
func systemdAgentArgs(base, key, imageID string) string {
	for _, v := range []string{base, key, imageID} {
		if v == "" || !agentArgSafe.MatchString(v) {
			return ""
		}
	}
	script := `B=/run/bootbeam-agent; case "$(uname -m)" in aarch64|arm64) A=arm64;; *) A=amd64;; esac; ` +
		`until [ -x $B ]; do { curl -fsSL -o $B "` + base + `/linuxagent?arch=$A" || wget -qO $B "` + base + `/linuxagent?arch=$A"; } 2>/dev/null && chmod 755 $B || { rm -f $B; sleep 3; }; done; ` +
		`exec $B -server ` + base + ` -key ` + key + ` -image ` + imageID
	unit := "[Unit]\nDescription=Bootbeam remote helper\nAfter=network-online.target\nWants=network-online.target\n" +
		"ConditionPathExists=!/etc/initrd-release\n[Service]\nExecStart=/bin/sh -c '" + script + "'\nRestart=always\nRestartSec=5\n"
	return " systemd.set_credential_binary=systemd.extra-unit." + agentUnitName + ":" +
		base64.StdEncoding.EncodeToString([]byte(unit)) + " systemd.wants=" + agentUnitName
}

// addSystemdAgent appends those arguments to a kernel command line, before a
// trailing " ---" if there is one, unless they are already there or the line
// would get too long.
func addSystemdAgent(args, base, key, imageID string) string {
	extra := systemdAgentArgs(base, key, imageID)
	if extra == "" || strings.Contains(args, "systemd.wants="+agentUnitName) || len(args)+len(extra) > maxCmdline {
		return args
	}
	if i := strings.Index(args, " ---"); i >= 0 {
		return args[:i] + extra + args[i:]
	}
	return args + extra
}
