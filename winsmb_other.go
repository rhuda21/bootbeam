//go:build !windows

package main

import "errors"

var errWindowsSMBUnsupported = errors.New("Windows file sharing is only available when Bootbeam runs on Windows")

var windowsShareSetup = func(a *App, im *Image, host string) (string, error) {
	return "", errWindowsSMBUnsupported
}

func ensureWindowsSMB(user, pass string) (bool, error) {
	return false, errWindowsSMBUnsupported
}

var errSMBStopPending = errors.New("Windows is still stopping its file-sharing services")

func (a *App) windowsSMBStop()            {}
func (a *App) windowsSMBInvalidate()      {}
func (a *App) windowsSMBUnshare()         {}
func (a *App) windowsSMBRestoreShares()   {}
func (a *App) windowsSMBReleaseMounts()   {}
func (a *App) windowsSMBForget(id string) {}
func (a *App) windowsSMBReset(winSMB, serverStopped, startedService bool) error {
	return nil
}
