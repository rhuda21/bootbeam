//go:build windows

package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// The Windows sharing operations (mounting ISOs, creating shares, managing the
// file-sharing service) need administrator rights. Asking for UAC once per
// operation is annoying, so Bootbeam starts one hidden copy of itself with
// administrator rights the first time such an operation is needed. That helper
// listens on a loopback HTTP port, guarded by a random token written to
// %LocalAppData%\Bootbeam\elevate.json, and exits when Bootbeam exits or after
// two hours without a request. If Bootbeam is already elevated no helper is
// needed and every operation runs in-process.

const (
	processQueryLimitedInformation = 0x1000
	stillActive                    = 259
	elevationIdleTimeout           = 2 * time.Hour
)

type elevationState struct {
	Addr    string    `json:"addr"`
	Token   string    `json:"token"`
	PID     int       `json:"pid"`
	Started time.Time `json:"started"`
}

var (
	elevationWinAPI = syscall.NewLazyDLL("kernel32.dll")
	procOpenProcess = elevationWinAPI.NewProc("OpenProcess")
	procExitCode    = elevationWinAPI.NewProc("GetExitCodeProcess")
	elevationMu     sync.Mutex
)

// maybeRunElevationHelper is called at the top of main. In the hidden elevated
// copy (-elevated-helper <state file>) it serves requests until stopped and
// returns true so main exits; a normal Bootbeam process returns false at once.
func maybeRunElevationHelper(helperMode bool, statePath string, parentPID int) bool {
	if !helperMode || statePath == "" {
		return false
	}
	if err := serveElevationHelper(statePath, parentPID); err != nil {
		fmt.Fprintln(os.Stderr, "Bootbeam elevated helper:", err)
	}
	return true
}

// elevationStatePath is the per-user location of the helper's loopback address
// and token. It lives under %LocalAppData%\Bootbeam.
func elevationStatePath() string {
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "Bootbeam", "elevate.json")
}

func writeElevationState(path string, st elevationState) error {
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + "." + strconv.Itoa(os.Getpid()) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		// Windows can refuse to replace a file another process is reading.
		os.Remove(path)
		if err2 := os.Rename(tmp, path); err2 != nil {
			return err2
		}
	}
	return nil
}

func readElevationState(path string) (*elevationState, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var st elevationState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, false
	}
	if st.Addr == "" || st.Token == "" || st.PID <= 0 {
		return nil, false
	}
	return &st, true
}

// processAlive reports whether pid is still running. PID 0 is treated as alive
// so callers using 0 to mean "no parent to watch" never stop the helper.
func processAlive(pid int) bool {
	if pid <= 0 {
		return true
	}
	h, _, callErr := procOpenProcess.Call(processQueryLimitedInformation, 0, uintptr(uint32(pid)))
	if h == 0 {
		// Access denied still means the process exists (for example, the
		// non-elevated dashboard asking about the elevated helper).
		if errno, ok := callErr.(syscall.Errno); ok && errno == 5 {
			return true
		}
		return false
	}
	defer syscall.CloseHandle(syscall.Handle(h))
	var code uint32
	ok, _, _ := procExitCode.Call(h, uintptr(unsafe.Pointer(&code)))
	if ok == 0 {
		return false
	}
	return code == stillActive
}

// windowsArgQuotes quotes one argument for a Windows command line. The simple
// form is enough for the paths Bootbeam passes to Start-Process.
func windowsArgQuotes(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

// elevationCall sends one request to the helper. The returned status is the
// HTTP status code; err is set only for connection or timeout failures.
func elevationCall(st *elevationState, method, path string, body []byte, timeout time.Duration) (string, int, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	req, err := http.NewRequest(method, "http://"+st.Addr+path, bytes.NewReader(body))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("X-Token", st.Token)
	if body != nil {
		req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	}
	client := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			Proxy:             nil,
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", resp.StatusCode, err
	}
	return string(out), resp.StatusCode, nil
}

// elevationAlive reports whether the helper recorded in st is still running
// and answers its authenticated ping.
func elevationAlive(st *elevationState) bool {
	if st == nil || st.Addr == "" || st.Token == "" || !processAlive(st.PID) {
		return false
	}
	_, status, err := elevationCall(st, http.MethodGet, "/ping", nil, time.Second)
	return err == nil && status == http.StatusOK
}

// ensureElevationHelper returns a running helper, starting one through UAC on
// first use. Concurrent callers wait for the same helper.
func ensureElevationHelper() (*elevationState, error) {
	elevationMu.Lock()
	defer elevationMu.Unlock()
	path := elevationStatePath()
	if st, ok := readElevationState(path); ok && elevationAlive(st) {
		return st, nil
	}
	os.Remove(path)

	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("could not find the Bootbeam program: %w", err)
	}
	args := "-elevated-helper " + windowsArgQuotes(path) +
		" -elevated-parent " + strconv.Itoa(os.Getpid())
	ps := "Start-Process -FilePath " + psQuote(exe) +
		" -Verb RunAs -WindowStyle Hidden -ArgumentList " + psQuote(args)
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden", "-Command", ps)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("Windows administrator approval was declined or failed: %s", msg)
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if st, ok := readElevationState(path); ok && elevationAlive(st) {
			return st, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil, errors.New("the Windows administrator helper did not start")
}

// serveElevationHelper is the hidden elevated process. It publishes its
// loopback address and token, serves /ping, /run and /stop, and exits when
// asked, when its parent Bootbeam process is gone, or after two idle hours.
func serveElevationHelper(path string, parentPID int) error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	token := randHex(32)
	st := elevationState{Addr: ln.Addr().String(), Token: token, PID: os.Getpid(), Started: time.Now()}
	if err := writeElevationState(path, st); err != nil {
		ln.Close()
		return err
	}

	var lastActivity int64
	atomic.StoreInt64(&lastActivity, time.Now().UnixNano())
	stopCh := make(chan struct{})
	var stopOnce sync.Once
	requestStop := func() {
		stopOnce.Do(func() { close(stopCh) })
	}
	var runMu sync.Mutex

	mux := http.NewServeMux()
	auth := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			atomic.StoreInt64(&lastActivity, time.Now().UnixNano())
			got := r.Header.Get("X-Token")
			if len(got) != len(token) || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			next(w, r)
		}
	}
	mux.HandleFunc("/ping", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "GET only", http.StatusMethodNotAllowed)
			return
		}
		io.WriteString(w, "ok")
	}))
	mux.HandleFunc("/run", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		script, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "could not read script", http.StatusBadRequest)
			return
		}
		runMu.Lock()
		out, err := runPowerShellDirect(string(script))
		runMu.Unlock()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		io.WriteString(w, out)
	}))
	mux.HandleFunc("/stop", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		io.WriteString(w, "stopping")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		// Let the response leave before the server starts shutting down.
		go func() {
			time.Sleep(20 * time.Millisecond)
			requestStop()
		}()
	}))

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(ln) }()

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var serveErr error
loop:
	for {
		select {
		case serveErr = <-serveDone:
			break loop
		case <-stopCh:
			break loop
		case <-ticker.C:
			if parentPID > 0 && !processAlive(parentPID) {
				break loop
			}
			if time.Since(time.Unix(0, atomic.LoadInt64(&lastActivity))) > elevationIdleTimeout {
				break loop
			}
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		srv.Close()
	}
	if st, ok := readElevationState(path); ok && st.Token == token {
		os.Remove(path)
	}
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return serveErr
	}
	return nil
}

// stopElevationHelper asks the helper to exit when Bootbeam shuts down. It is
// safe to call when no helper was ever started.
func stopElevationHelper() {
	path := elevationStatePath()
	st, ok := readElevationState(path)
	if !ok {
		return
	}
	if _, _, err := elevationCall(st, http.MethodPost, "/stop", nil, 2*time.Second); err != nil {
		if p, e := os.FindProcess(st.PID); e == nil {
			_ = p.Kill()
		}
	}
	os.Remove(path)
}

// runElevatedPowerShell runs a PowerShell script through the persistent
// elevated helper, asking for UAC only the first time. With Bootbeam already
// elevated, runPowerShell calls runPowerShellDirect instead of this.
func runElevatedPowerShell(script string) (string, error) {
	st, err := ensureElevationHelper()
	if err != nil {
		return "", err
	}
	// Stopping Windows file sharing can wait for the Computer Browser service
	// and the SMB drivers to reach Stopped, which can take a few minutes on a
	// slow or busy machine.
	out, status, err := elevationCall(st, http.MethodPost, "/run", []byte(script), 8*time.Minute)
	if err != nil {
		return "", fmt.Errorf("Windows administrator helper failed: %w", err)
	}
	if status != http.StatusOK {
		msg := strings.TrimSpace(out)
		if msg == "" {
			msg = fmt.Sprintf("helper returned HTTP %d", status)
		}
		return "", errors.New("Windows administrator operation failed: " + msg)
	}
	return out, nil
}
