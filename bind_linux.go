//go:build linux

package main

import (
	"syscall"
)

// Linux: one wildcard socket per network device (SO_BINDTODEVICE). Sockets bound
// to different devices may share a port, and still receive broadcasts.
func bindControl(ifc ifaceInfo) func(network, address string, c syscall.RawConn) error {
	return func(network, address string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptString(int(fd), syscall.SOL_SOCKET, syscall.SO_BINDTODEVICE, ifc.Name)
		}); err != nil {
			return err
		}
		return serr
	}
}

func bindAddr(ifc ifaceInfo, port int) string { return ":" + itoa(port) }
