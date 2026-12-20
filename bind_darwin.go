//go:build darwin

package main

import (
	"net"
	"syscall"
)

const ipBoundIf = 25 // IP_BOUND_IF (not exported by package syscall)

// macOS: wildcard sockets pinned to one interface with IP_BOUND_IF. They share
// the port through SO_REUSEPORT, which delivers broadcasts to each of them.
func bindControl(ifc ifaceInfo) func(network, address string, c syscall.RawConn) error {
	return func(network, address string, c syscall.RawConn) error {
		idx := 0
		if i, err := net.InterfaceByName(ifc.Name); err == nil {
			idx = i.Index
		}
		var serr error
		if err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
			if serr == nil {
				serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEPORT, 1)
			}
			if serr == nil && idx != 0 {
				serr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, ipBoundIf, idx)
			}
		}); err != nil {
			return err
		}
		return serr
	}
}

func bindAddr(ifc ifaceInfo, port int) string { return ":" + itoa(port) }
