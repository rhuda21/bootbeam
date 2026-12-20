//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"
)

// The dashboard on Windows opens in an Edge or Chrome app window started with
// its own profile folder. That window is a child process Bootbeam owns, so it
// can be closed when Bootbeam stops.
//
// The browser is put in a Windows Job Object with "kill on job close". That
// makes the window close on every exit path: the Quit button, the console
// window being closed, Ctrl+C, and even if Bootbeam is killed from Task Manager
// (Windows closes the job handle when the process dies). If creating the job
// fails, the process is still tracked and terminated directly on shutdown.

const (
	jobObjectExtendedLimitInformation = 9
	jobObjectLimitKillOnJobClose      = 0x00002000
	processSetQuota                   = 0x0100
	processTerminate                  = 0x0001
)

var (
	kernel32Browser              = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW         = kernel32Browser.NewProc("CreateJobObjectW")
	procSetInformationJobObject  = kernel32Browser.NewProc("SetInformationJobObject")
	procAssignProcessToJobObject = kernel32Browser.NewProc("AssignProcessToJobObject")
	procTerminateJobObject       = kernel32Browser.NewProc("TerminateJobObject")
	appWindowMu                  sync.Mutex
	appWindowJob                 syscall.Handle
	appWindowProc                *os.Process
)

// newKillOnCloseJob creates an unnamed job object configured to terminate its
// processes when the last handle to it closes.
func newKillOnCloseJob() (syscall.Handle, error) {
	r1, _, e1 := procCreateJobObjectW.Call(0, 0)
	if r1 == 0 {
		return 0, winCallErr("CreateJobObjectW", e1)
	}
	job := syscall.Handle(r1)

	// Use a zeroed raw buffer instead of a Go struct: JOBOBJECT_BASIC_LIMIT_
	// INFORMATION has different padding on 32-bit and 64-bit Windows, while
	// LimitFlags always sits at byte offset 16. The whole structure is zero
	// except for LimitFlags.
	var info [144]byte
	*(*uint32)(unsafe.Pointer(&info[16])) = jobObjectLimitKillOnJobClose
	size := uintptr(144)
	if unsafe.Sizeof(uintptr(0)) == 4 {
		size = 112
	}
	r1, _, e1 = procSetInformationJobObject.Call(uintptr(job), jobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info[0])), size)
	if r1 == 0 {
		syscall.CloseHandle(job)
		return 0, winCallErr("SetInformationJobObject", e1)
	}
	return job, nil
}

func winCallErr(name string, err error) error {
	if err == nil || err == syscall.Errno(0) {
		return fmt.Errorf("%s failed", name)
	}
	return fmt.Errorf("%s: %w", name, err)
}

// startAppWindow launches a browser app window and puts it in a job object so
// it can be closed together with Bootbeam.
func startAppWindow(exe string, args []string) error {
	cmd := exec.Command(exe, args...)
	if err := cmd.Start(); err != nil {
		return err
	}

	var job syscall.Handle
	if j, err := newKillOnCloseJob(); err == nil {
		h, openErr := syscall.OpenProcess(processSetQuota|processTerminate, false, uint32(cmd.Process.Pid))
		if openErr == nil {
			ok, _, _ := procAssignProcessToJobObject.Call(uintptr(j), uintptr(h))
			syscall.CloseHandle(h)
			if ok != 0 {
				job = j
			} else {
				syscall.CloseHandle(j)
			}
		} else {
			syscall.CloseHandle(j)
		}
	}

	appWindowMu.Lock()
	oldJob := appWindowJob
	appWindowJob = job
	appWindowProc = cmd.Process
	appWindowMu.Unlock()
	if oldJob != 0 {
		procTerminateJobObject.Call(uintptr(oldJob), 1)
		syscall.CloseHandle(oldJob)
	}
	return nil
}

// closeAppWindow closes the browser window Bootbeam opened through the app
// launcher. It is safe to call when no window was opened or twice.
func closeAppWindow() {
	appWindowMu.Lock()
	job, proc := appWindowJob, appWindowProc
	appWindowJob, appWindowProc = 0, nil
	appWindowMu.Unlock()

	if job != 0 {
		procTerminateJobObject.Call(uintptr(job), 1)
		syscall.CloseHandle(job)
	}
	if proc != nil {
		_ = proc.Kill()
	}
}
