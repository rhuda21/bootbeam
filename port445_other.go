//go:build !windows

package main

import "errors"

// The Windows "Server" service only exists on Windows. These stubs keep the
// status and API code compiling everywhere; they are never reached there.

func isElevated() bool     { return false }
func portBusy(string) bool { return false }

func stopServerService() error {
	return errors.New("Windows file sharing is only managed on Windows")
}

func startServerService() error {
	return errors.New("Windows file sharing is only managed on Windows")
}
