package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Capture mode copies a physical disk from a reference computer, running in
// Windows PE, into a new fixed VHD on this server. The helper in Windows PE
// reads the raw disk and sends only the parts that are not blank.

const (
	captureChunkMax = 8 << 20
	captureStall    = 3 * time.Minute
	captureMinSize  = int64(64 << 20)
)

// agentDisk is one physical disk the helper found in the reference computer.
type agentDisk struct {
	N     int    `json:"n"`
	Size  int64  `json:"size"`
	Model string `json:"model,omitempty"`
	Bus   string `json:"bus,omitempty"`
}

// captureState is one capture, from the dashboard click to the finished disk.
type captureState struct {
	State   string    `json:"state"` // starting, running, done, failed
	Session string    `json:"-"`
	Name    string    `json:"name"`
	DiskNo  int       `json:"diskNo"`
	Size    int64     `json:"size"`
	Done    int64     `json:"done"`
	Sent    int64     `json:"sent"`
	Msg     string    `json:"msg,omitempty"`
	DiskID  string    `json:"diskId,omitempty"`
	Started time.Time `json:"started"`
	updated time.Time
	f       *os.File
	path    string
}

// CaptureInfo is what the dashboard sees for a computer in capture mode.
type CaptureInfo struct {
	Disks   []agentDisk   `json:"disks"`
	Capture *captureState `json:"capture,omitempty"`
}

func cleanDiskName(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 80 || strings.ContainsAny(s, "\r\n\x00") {
		return "", false
	}
	return s, true
}

// captureInfoLocked builds the dashboard view. a.mu must be held.
func (a *App) captureInfoLocked(mac string) *CaptureInfo {
	ag := a.agents[mac]
	if ag == nil || !ag.capture {
		return nil
	}
	info := &CaptureInfo{Disks: ag.disks}
	if c := a.captures[mac]; c != nil {
		a.captureSweepLocked(c)
		cp := *c
		info.Capture = &cp
	}
	return info
}

// captureSweepLocked fails a capture whose computer stopped sending data.
func (a *App) captureSweepLocked(c *captureState) {
	if (c.State == "running" || c.State == "starting") && time.Since(c.updated) > captureStall {
		a.captureFailLocked(c, "the computer stopped sending data")
	}
}

func (a *App) captureFailLocked(c *captureState, msg string) {
	if c.f != nil {
		c.f.Close()
		c.f = nil
	}
	if c.path != "" {
		os.Remove(c.path)
		c.path = ""
	}
	c.State, c.Msg, c.updated = "failed", msg, time.Now()
}

// hAgentCapture serves the helper's four capture calls.
func (a *App) hAgentCapture(w http.ResponseWriter, r *http.Request, op string) {
	mac := strings.ToLower(r.URL.Query().Get("id"))
	switch op {
	case "begin":
		a.captureBegin(w, r, mac)
		return
	case "data", "progress", "end":
	default:
		http.NotFound(w, r)
		return
	}
	session := r.URL.Query().Get("session")
	a.mu.Lock()
	c := a.captures[mac]
	if c == nil || c.Session == "" || c.Session != session || c.State != "running" {
		a.mu.Unlock()
		http.Error(w, "no capture is running for this session", http.StatusConflict)
		return
	}
	c.updated = time.Now()
	switch op {
	case "data":
		a.mu.Unlock()
		off, err := strconv.ParseInt(r.URL.Query().Get("off"), 10, 64)
		if err != nil || off < 0 {
			http.Error(w, "bad offset", http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, captureChunkMax+1))
		if err != nil || len(body) == 0 || len(body) > captureChunkMax {
			http.Error(w, "bad data", http.StatusBadRequest)
			return
		}
		a.mu.Lock()
		if c.State != "running" || c.f == nil {
			a.mu.Unlock()
			http.Error(w, "capture is no longer running", http.StatusConflict)
			return
		}
		if off+int64(len(body)) > c.Size {
			a.mu.Unlock()
			http.Error(w, "data is beyond the end of the disk", http.StatusBadRequest)
			return
		}
		f := c.f
		a.mu.Unlock()
		if _, err := f.WriteAt(body, off); err != nil {
			a.mu.Lock()
			a.captureFailLocked(c, "could not write on the server: "+err.Error())
			a.mu.Unlock()
			a.notify()
			http.Error(w, "write failed: "+err.Error(), http.StatusInsufficientStorage)
			return
		}
		a.mu.Lock()
		c.Sent += int64(len(body))
		if end := off + int64(len(body)); end > c.Done {
			c.Done = end
		}
		a.mu.Unlock()
	case "progress":
		done, _ := strconv.ParseInt(r.URL.Query().Get("done"), 10, 64)
		if done > c.Done && done <= c.Size {
			c.Done = done
		}
		a.mu.Unlock()
		a.notify()
	case "end":
		ok := r.URL.Query().Get("ok") == "1"
		msg := r.URL.Query().Get("msg")
		if len(msg) > 200 {
			msg = msg[:200]
		}
		if !ok {
			if msg == "" {
				msg = "the capture failed"
			}
			a.captureFailLocked(c, msg)
			a.mu.Unlock()
			a.notify()
			w.WriteHeader(http.StatusOK)
			return
		}
		f := c.f
		c.f = nil
		a.mu.Unlock()
		err := f.Sync()
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		a.mu.Lock()
		if err != nil {
			c.f = nil
			a.captureFailLocked(c, "could not save the disk: "+err.Error())
			a.mu.Unlock()
			a.notify()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		disk := &Disk{ID: filepath.Base(c.path), Name: c.Name, Path: c.path, Size: c.Size, Format: diskFormatVHDFixed, Attached: true, Created: time.Now()}
		disk.ID = strings.TrimSuffix(disk.ID, ".vhd")
		a.st.Disks = append(a.st.Disks, disk)
		a.saveLocked()
		c.State, c.Done, c.DiskID, c.path = "done", c.Size, disk.ID, ""
		a.mu.Unlock()
		a.ensureSMB()
		a.notify()
	}
	w.WriteHeader(http.StatusOK)
}

func (a *App) captureBegin(w http.ResponseWriter, r *http.Request, mac string) {
	var req struct {
		Disk int    `json:"disk"`
		Size int64  `json:"size"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if req.Size < captureMinSize || req.Size > maxVirtualDiskSize || req.Size%512 != 0 {
		http.Error(w, "this disk size cannot be captured (64 MB to 2 TB, whole sectors)", http.StatusBadRequest)
		return
	}
	a.mu.Lock()
	c := a.captures[mac]
	if c == nil || c.State != "starting" || c.DiskNo != req.Disk {
		a.mu.Unlock()
		http.Error(w, "capture was not requested from the dashboard", http.StatusConflict)
		return
	}
	id := "disk-" + randHex(6)
	path := filepath.Join(a.dir, "disks", id+".vhd")
	a.mu.Unlock()

	err := os.MkdirAll(filepath.Dir(path), 0o755)
	if err == nil {
		err = createFixedVHD(path, req.Size)
	}
	if err != nil {
		os.Remove(path)
		a.mu.Lock()
		a.captureFailLocked(c, "could not create the disk on the server: "+err.Error())
		a.mu.Unlock()
		a.notify()
		http.Error(w, "could not create the disk: "+err.Error(), http.StatusInsufficientStorage)
		return
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		os.Remove(path)
		http.Error(w, "could not open the new disk: "+err.Error(), http.StatusInternalServerError)
		return
	}
	a.mu.Lock()
	c.State, c.Size, c.Done, c.Sent = "running", req.Size, 0, 0
	c.Session, c.f, c.path, c.updated = randHex(8), f, path, time.Now()
	session := c.Session
	a.mu.Unlock()
	a.notify()
	writeJSON(w, map[string]any{"session": session})
}

// captureRequest queues the dashboard's "capture this disk" command.
func (a *App) captureRequest(mac string, disk int, name string) error {
	name, ok := cleanDiskName(name)
	if !ok {
		return fmt.Errorf("enter a name for the new disk (up to 80 characters)")
	}
	if disk < 0 || disk > 63 {
		return fmt.Errorf("choose a disk")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	ag := a.agents[mac]
	if ag == nil || !ag.capture {
		return fmt.Errorf("this computer is not running in capture mode")
	}
	found := false
	for _, d := range ag.disks {
		if d.N == disk {
			found = true
		}
	}
	if !found {
		return fmt.Errorf("that disk was not found in the computer")
	}
	if c := a.captures[mac]; c != nil {
		a.captureSweepLocked(c)
		if c.State == "starting" || c.State == "running" {
			return fmt.Errorf("a capture is already running on this computer")
		}
	}
	a.captures[mac] = &captureState{State: "starting", Name: name, DiskNo: disk, Started: time.Now(), updated: time.Now()}
	a.agentSeq++
	if len(ag.cmds) < 50 {
		ag.cmds = append(ag.cmds, agentCommand{ID: a.agentSeq, Type: "capture", Amount: disk, Text: name})
	}
	return nil
}

func (a *App) captureCancel(mac string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ag := a.agents[mac]; ag != nil {
		a.agentSeq++
		ag.cmds = append(ag.cmds, agentCommand{ID: a.agentSeq, Type: "capture-cancel"})
	}
}

// captureScript is install.bat for capture mode: it starts the network and
// the helper and then waits. It never touches the computer's disks.
func (a *App) captureScript(im *Image, host string) string {
	a.mu.Lock()
	agentKey := a.st.Config.AgentKey
	a.mu.Unlock()

	var b strings.Builder
	b.WriteString("@echo off\r\n")
	b.WriteString("echo.\r\n")
	b.WriteString("echo Bootbeam CAPTURE MODE: nothing on this computer is changed.\r\n")
	a.driverPlanFor(im).writeBatch(&b)
	b.WriteString("echo Bootbeam: starting the network (wpeinit)...\r\n")
	b.WriteString("start \"\" /b \"%SystemRoot%\\System32\\wpeinit.exe\"\r\n")
	base, ok := batchBaseURL(host, a.httpPort)
	if !ok {
		b.WriteString("echo Bootbeam: cannot work out the server address.\r\npause\r\nexit /b 1\r\n")
		return b.String()
	}
	b.WriteString("set \"AGENT=%SystemRoot%\\System32\\winpeagent.exe\"\r\n")
	b.WriteString("if /i \"%PROCESSOR_ARCHITECTURE%\"==\"x86\" set \"AGENT=%SystemRoot%\\System32\\winpeagent32.exe\"\r\n")
	b.WriteString("if exist \"%AGENT%\" start \"\" /b \"%AGENT%\" -server " + base + " -key " + batValue(agentKey) +
		" -image " + batValue(im.ID) + " -capture >nul 2>&1\r\n")
	b.WriteString("set \"SRV=" + batValue(host) + "\"\r\n")
	b.WriteString("set /a WAIT=0\r\n")
	b.WriteString(":waitnet\r\n")
	b.WriteString("ping -n 1 -w 1000 %SRV% >nul 2>&1\r\n")
	b.WriteString("if not errorlevel 1 goto ready\r\n")
	b.WriteString("set /a WAIT+=1\r\n")
	b.WriteString("if %WAIT% EQU 8 call :loaddrivers\r\n")
	b.WriteString("if %WAIT% GEQ 120 goto nonet\r\n")
	b.WriteString("ping -n 2 127.0.0.1 >nul\r\n")
	b.WriteString("goto waitnet\r\n")
	b.WriteString(":nonet\r\n")
	b.WriteString("echo Bootbeam: the network did not come up. Add a network driver on the Drivers page and try again.\r\n")
	b.WriteString("goto stay\r\n")
	b.WriteString(":ready\r\n")
	b.WriteString("echo.\r\n")
	b.WriteString("echo Bootbeam: connected. In the Bootbeam dashboard open Computers, choose this computer\r\n")
	b.WriteString("echo and press Capture disk. Keep this window open until the capture has finished.\r\n")
	b.WriteString(":stay\r\n")
	b.WriteString("cmd /k\r\n")
	b.WriteString("exit /b 0\r\n")
	b.WriteString(":loaddrivers\r\n")
	b.WriteString("for %%N in (net1kx64.inf net1qx64.inf net1yx64.inf netrtl64.inf netb57va.inf netnvm64.inf) do for /d %%D in (\"%SystemRoot%\\System32\\DriverStore\\FileRepository\\%%N_*\") do drvload \"%%D\\%%N\"\r\n")
	b.WriteString("net start dhcp >nul 2>&1\r\n")
	b.WriteString("ipconfig /renew >nul 2>&1\r\n")
	b.WriteString("exit /b 0\r\n")
	return b.String()
}
