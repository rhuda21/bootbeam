//go:build !windows

package main

import "errors"

// The Windows app-window launcher and Job Object tracking only exist on
// Windows. Elsewhere Bootbeam opens the default browser, which it does not own.
func startAppWindow(string, []string) error {
	return errors.New("app windows are only managed on Windows")
}

func closeAppWindow() {}
