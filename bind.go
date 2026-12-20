package main

import (
	"context"
	"net"
	"strconv"
)

// listenOnIface opens a UDP socket that only sees traffic of ONE network
// connection, so that with several connections selected we always know which
// network a PXE request came from (and answer with that network's address).
// How "only this connection" is done differs per OS: see bind_*.go.
func listenOnIface(ifc ifaceInfo, port int) (net.PacketConn, error) {
	lc := net.ListenConfig{Control: bindControl(ifc)}
	return lc.ListenPacket(context.Background(), "udp4", bindAddr(ifc, port))
}

// listenUnicast opens a UDP socket on this connection's own address (used by
// TFTP, whose clients always send to our IP, never to a broadcast address).
func listenUnicast(ifc ifaceInfo, port int) (net.PacketConn, error) {
	return net.ListenPacket("udp4", net.JoinHostPort(ifc.IP, strconv.Itoa(port)))
}
