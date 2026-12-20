//go:build !linux && !windows && !darwin

package main

import "syscall"

// Other systems: no per-connection binding; a second connection will fail to
// start ("address in use") and the first one keeps working.
func bindControl(ifc ifaceInfo) func(network, address string, c syscall.RawConn) error { return nil }

func bindAddr(ifc ifaceInfo, port int) string { return ":" + itoa(port) }
