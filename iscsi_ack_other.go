//go:build !windows

package main

import "net"

// ackAtOnce is only needed on Windows.
func ackAtOnce(net.Conn) error { return nil }
