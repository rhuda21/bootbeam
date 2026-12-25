package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// resetConfirmText is the phrase the user must type, and the API must receive,
// before Bootbeam erases anything.
const resetConfirmText = "RESET"

// hReset erases the managed data folder and stops Bootbeam so the next start
// is a fresh installation. The request must explicitly contain the typed
// confirmation phrase.
func (a *App) hReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Confirm string `json:"confirm"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Confirm) != resetConfirmText {
		http.Error(w, "type RESET to confirm the reset", http.StatusBadRequest)
		return
	}
	if err := a.resetData(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]string{"status": "reset"})
	a.signalShutdown()
}

// resetData stops every service, restores Windows file sharing if Bootbeam had
// changed it, closes open files, erases everything in the data folder and
// recreates the empty layout of a fresh installation.
func (a *App) resetData() error {
	if strings.TrimSpace(a.dir) == "" {
		return errors.New("no Bootbeam data folder is configured")
	}
	a.mu.Lock()
	cfg := a.st.Config
	startedWindowsSMB := a.winSMBStartedService
	a.mu.Unlock()

	a.stopNetboot()
	if err := a.windowsSMBReset(cfg.WinSMB, cfg.ServerStopped, startedWindowsSMB); err != nil {
		return fmt.Errorf("could not restore Windows file sharing before resetting: %w", err)
	}

	// iSCSI sessions release overlays and base images after their sockets close.
	a.waitForCOWIdle(3 * time.Second)

	if a.logFile != nil {
		log.SetOutput(os.Stderr)
		_ = a.logFile.Close()
		a.logFile = nil
	}
	a.mu.Lock()
	for id, iso := range a.isos {
		iso.close()
		delete(a.isos, id)
	}
	for _, c := range a.captures {
		if c == nil {
			continue
		}
		if c.f != nil {
			_ = c.f.Close()
			c.f = nil
		}
		c.State, c.Msg, c.path = "failed", "Bootbeam was reset", ""
	}
	a.mu.Unlock()
	a.xpdMu.Lock()
	a.xpdCache = nil
	a.xpdMu.Unlock()

	entries, err := os.ReadDir(a.dir)
	if err != nil {
		return fmt.Errorf("could not read data folder: %w", err)
	}
	var failed []string
	for _, entry := range entries {
		p := filepath.Join(a.dir, entry.Name())
		if err := removeAllRetry(p, 3*time.Second); err != nil {
			failed = append(failed, entry.Name()+": "+err.Error())
		}
	}
	if len(failed) > 0 {
		return errors.New("could not erase all Bootbeam data: " + strings.Join(failed, "; "))
	}

	for _, name := range []string{"images", "ipxe", "disks", "overlays"} {
		if err := os.MkdirAll(filepath.Join(a.dir, name), 0o755); err != nil {
			return fmt.Errorf("could not prepare fresh data folder: %w", err)
		}
	}
	log.Println("Bootbeam data was reset")
	return nil
}

func (a *App) waitForCOWIdle(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for {
		a.cowMu.Lock()
		busy := len(a.cowOverlays) > 0 || len(a.cowBaseRefs) > 0
		for _, b := range a.cowBusy {
			if b {
				busy = true
				break
			}
		}
		a.cowMu.Unlock()
		if !busy || time.Now().After(deadline) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func removeAllRetry(path string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		err := os.RemoveAll(path)
		if err == nil || os.IsNotExist(err) {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		// Read-only files copied into the drivers folder otherwise stay put on
		// Windows.
		_ = filepath.WalkDir(path, func(p string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if d.IsDir() {
				_ = os.Chmod(p, 0o700)
			} else {
				_ = os.Chmod(p, 0o600)
			}
			return nil
		})
		time.Sleep(100 * time.Millisecond)
	}
}
