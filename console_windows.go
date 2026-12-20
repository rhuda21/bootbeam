//go:build windows

package main

import (
	"errors"
	"fmt"
	"syscall"
	"time"
)

const ctrlCloseEvent = 2

var (
	kernel32                 = syscall.NewLazyDLL("kernel32.dll")
	setConsoleCtrlHandler    = kernel32.NewProc("SetConsoleCtrlHandler")
	consoleCloseCallbackAddr uintptr
)

func installConsoleCloseHandler(requestShutdown func(), shutdownDone <-chan struct{}) error {
	consoleCloseCallbackAddr = syscall.NewCallback(func(event uintptr) uintptr {
		if event != ctrlCloseEvent {
			return 0
		}
		requestShutdown()
		timer := time.NewTimer(4 * time.Second)
		defer timer.Stop()
		select {
		case <-shutdownDone:
		case <-timer.C:
		}
		return 1
	})
	result, _, err := setConsoleCtrlHandler.Call(consoleCloseCallbackAddr, 1)
	if result == 0 {
		if err == nil {
			return errors.New("SetConsoleCtrlHandler failed")
		}
		return fmt.Errorf("SetConsoleCtrlHandler: %w", err)
	}
	return nil
}
