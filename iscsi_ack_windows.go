//go:build windows

package main

import (
	"net"
	"syscall"
	"unsafe"
)

// sioTCPSetAckFrequency is SIO_TCP_SET_ACK_FREQUENCY from mstcpip.h.
const sioTCPSetAckFrequency = 0x98000017

// ackAtOnce makes Windows acknowledge every packet of a connection at once.
// iPXE waits for that after each packet it sends, and Windows would otherwise
// hold it back for about 45 ms, so writing 64 KB took it 12 seconds.
func ackAtOnce(conn net.Conn) error {
	tc, ok := conn.(*net.TCPConn)
	if !ok {
		return nil
	}
	raw, err := tc.SyscallConn()
	if err != nil {
		return err
	}
	var result error
	err = raw.Control(func(fd uintptr) {
		var returned uint32
		frequency := uint32(1)
		result = syscall.WSAIoctl(syscall.Handle(fd), sioTCPSetAckFrequency,
			(*byte)(unsafe.Pointer(&frequency)), uint32(unsafe.Sizeof(frequency)),
			nil, 0, &returned, nil, 0)
	})
	if err != nil {
		return err
	}
	return result
}
