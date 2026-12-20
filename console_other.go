//go:build !windows

package main

func installConsoleCloseHandler(requestShutdown func(), shutdownDone <-chan struct{}) error {
	return nil
}
