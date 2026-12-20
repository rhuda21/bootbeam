//go:build windows

package main

import "syscall"

// Windows: a socket bound to one of our addresses still receives the broadcasts
// that arrive on that connection, so binding to the IP is enough.
func bindControl(ifc ifaceInfo) func(network, address string, c syscall.RawConn) error { return nil }

func bindAddr(ifc ifaceInfo, port int) string { return ifc.IP + ":" + itoa(port) }
