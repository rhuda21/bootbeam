package main

import (
	"crypto/subtle"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// The WinPE agent is a second, tiny program (agent/main.go) that bootbeam.exe
// embeds and wimboot injects. It shows the Windows PE / Setup screen in the
// dashboard and performs what the page asks: clicks, keys and commands.

type agentCommand struct {
	ID     int    `json:"id"`
	Type   string `json:"type"`
	X      int    `json:"x,omitempty"`
	Y      int    `json:"y,omitempty"`
	Button string `json:"button,omitempty"`
	Key    string `json:"key,omitempty"`
	Text   string `json:"text,omitempty"`
	Amount int    `json:"amount,omitempty"`
}

type agentResult struct {
	ID     int       `json:"id"`
	OK     bool      `json:"ok"`
	Output string    `json:"output"`
	At     time.Time `json:"at"`
}

type agentConn struct {
	name    string
	w, h    int
	last    time.Time
	shot    []byte
	shotAt  time.Time
	want    bool // the page is waiting for a new picture
	cmds    []agentCommand
	capture bool        // started in capture mode
	disks   []agentDisk // physical disks the helper found
	results []agentResult
}

func (a *App) agentByID(id string) *agentConn {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.agents[id]
}

func (a *App) agentKeyOK(r *http.Request) bool {
	a.mu.Lock()
	want := a.st.Config.AgentKey
	a.mu.Unlock()
	got := r.URL.Query().Get("key")
	return want != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// hAgent serves the four calls the WinPE helper makes. The key from
// install.bat is the only credential.
func (a *App) hAgent(w http.ResponseWriter, r *http.Request) {
	if !a.agentKeyOK(r) {
		http.Error(w, "bad agent key", http.StatusForbidden)
		return
	}
	op := strings.TrimPrefix(r.URL.Path, "/agent/")
	if strings.HasPrefix(op, "capture/") {
		a.hAgentCapture(w, r, strings.TrimPrefix(op, "capture/"))
		return
	}
	switch op {
	case "register":
		a.agentRegister(w, r)
	case "poll":
		a.agentPoll(w, r)
	case "shot":
		a.agentShot(w, r)
	case "status":
		a.agentStatus(w, r)
	case "result":
		a.agentResult(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (a *App) agentRegister(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MAC   string `json:"mac"`
		Name  string `json:"name"`
		Arch  string `json:"arch"`
		Image string `json:"image"`
		OS    string `json:"os"`
		W     int    `json:"w"`
		H     int    `json:"h"`
		// Capture mode: the helper lists the computer's physical disks.
		Capture bool        `json:"capture"`
		Disks   []agentDisk `json:"disks"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		http.Error(w, "bad registration", http.StatusBadRequest)
		return
	}
	id := strings.ToLower(strings.TrimSpace(req.MAC))
	if id == "" || len(id) > 40 {
		id = "agent-" + randHex(4)
	}
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)

	// Use the image's display name so the dashboard row reads like the menu.
	a.mu.Lock()
	imageName := req.Image
	for _, im := range a.st.Images {
		if im.ID == req.Image || im.Name == req.Image {
			imageName = im.Name
		}
	}
	a.mu.Unlock()
	stage := "WinPE agent connected"
	osName := "windows"
	if strings.EqualFold(req.OS, "linux") {
		stage = "Linux agent connected"
		osName = "linux"
	}
	a.touch(ip, id, req.Arch, stage, imageName)
	// The dashboard labels the screen and the command box by operating system.
	a.mu.Lock()
	for _, x := range a.clients {
		if x.MAC == id {
			x.OS = osName
			break
		}
	}
	a.mu.Unlock()

	a.mu.Lock()
	c := a.agents[id]
	if c == nil {
		c = &agentConn{}
		a.agents[id] = c
	}
	c.name = req.Name
	c.capture = req.Capture
	if req.Capture {
		if len(req.Disks) > 64 {
			req.Disks = req.Disks[:64]
		}
		for i := range req.Disks {
			if len(req.Disks[i].Model) > 80 {
				req.Disks[i].Model = req.Disks[i].Model[:80]
			}
			if len(req.Disks[i].Bus) > 16 {
				req.Disks[i].Bus = req.Disks[i].Bus[:16]
			}
		}
		c.disks = req.Disks
	}
	c.w, c.h = req.W, req.H
	c.last = time.Now()
	a.mu.Unlock()
	log.Printf("Agent: %s (%s) connected from %s", req.Name, id, ip)
	a.notify()
	writeJSON(w, map[string]any{"id": id, "interval": 700})
}

// agentPoll hands the helper any clicks/keys/commands and asks for a picture
// when the dashboard is watching.
func (a *App) agentPoll(w http.ResponseWriter, r *http.Request) {
	id := strings.ToLower(r.URL.Query().Get("id"))
	a.mu.Lock()
	c := a.agents[id]
	if c == nil {
		a.mu.Unlock()
		http.Error(w, "not registered", http.StatusNotFound)
		return
	}
	c.last = time.Now()
	reply := struct {
		Shot     bool           `json:"shot"`
		Commands []agentCommand `json:"commands"`
	}{Shot: c.want, Commands: c.cmds}
	c.want = false
	c.cmds = nil
	a.mu.Unlock()
	writeJSON(w, reply)
}

func (a *App) agentShot(w http.ResponseWriter, r *http.Request) {
	id := strings.ToLower(r.URL.Query().Get("id"))
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil || len(body) == 0 {
		http.Error(w, "empty picture", http.StatusBadRequest)
		return
	}
	a.mu.Lock()
	if c := a.agents[id]; c != nil {
		c.shot = body
		c.shotAt = time.Now()
		c.last = c.shotAt
	}
	a.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (a *App) agentStatus(w http.ResponseWriter, r *http.Request) {
	id := strings.ToLower(r.URL.Query().Get("id"))
	var req struct {
		Stage string `json:"stage"`
		W     int    `json:"w"`
		H     int    `json:"h"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&req); err != nil {
		http.Error(w, "bad status", http.StatusBadRequest)
		return
	}
	a.mu.Lock()
	if c := a.agents[id]; c != nil {
		c.last = time.Now()
		if req.W > 0 {
			c.w, c.h = req.W, req.H
		}
	}
	a.mu.Unlock()
	if stage := strings.TrimSpace(req.Stage); stage != "" {
		if len(stage) > 120 {
			stage = stage[:120]
		}
		ip, _, _ := net.SplitHostPort(r.RemoteAddr)
		a.touch(ip, id, "", stage, "")
	}
	w.WriteHeader(http.StatusOK)
}

func (a *App) agentResult(w http.ResponseWriter, r *http.Request) {
	id := strings.ToLower(r.URL.Query().Get("id"))
	var res agentResult
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<17)).Decode(&res); err != nil {
		http.Error(w, "bad result", http.StatusBadRequest)
		return
	}
	res.At = time.Now()
	a.mu.Lock()
	if c := a.agents[id]; c != nil {
		c.last = time.Now()
		c.results = append(c.results, res)
		if len(c.results) > 20 {
			c.results = c.results[len(c.results)-20:]
		}
	}
	a.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

// hClientAction serves the dashboard's side of the agent: the latest picture,
// queued input, and command output.
func (a *App) hClientAction(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/clients/")
	i := strings.LastIndex(rest, "/")
	if i < 0 {
		http.NotFound(w, r)
		return
	}
	id := strings.ToLower(rest[:i])
	action := rest[i+1:]

	switch action {
	case "screen":
		if r.Method != http.MethodGet {
			http.Error(w, "GET only", http.StatusMethodNotAllowed)
			return
		}
		a.mu.Lock()
		c := a.agents[id]
		if c == nil {
			a.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		var shot []byte
		if c.shot != nil {
			shot = append([]byte(nil), c.shot...)
		}
		// Ask for the next frame on every request: the page polls a little
		// slower than the helper, so this keeps the picture live.
		c.want = true
		w.Header().Set("X-Screen-W", strconv.Itoa(c.w))
		w.Header().Set("X-Screen-H", strconv.Itoa(c.h))
		a.mu.Unlock()
		if shot == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(shot)

	case "command":
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var req agentCommand
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&req); err != nil {
			http.Error(w, "bad command", http.StatusBadRequest)
			return
		}
		switch req.Type {
		case "click", "move", "wheel", "key", "text", "run":
		case "capture":
			if err := a.captureRequest(id, req.Amount, req.Text); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			a.notify()
			writeJSON(w, map[string]any{"ok": true})
			return
		case "capture-cancel":
			a.captureCancel(id)
			writeJSON(w, map[string]any{"ok": true})
			return
		default:
			http.Error(w, "unknown command", http.StatusBadRequest)
			return
		}
		req.ID = 0
		if len(req.Text) > 500 {
			req.Text = req.Text[:500]
		}
		if len(req.Key) > 24 {
			req.Key = req.Key[:24]
		}
		if req.X < 0 {
			req.X = 0
		}
		if req.Y < 0 {
			req.Y = 0
		}
		a.mu.Lock()
		c := a.agents[id]
		if c == nil {
			a.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		a.agentSeq++
		req.ID = a.agentSeq
		if len(c.cmds) < 50 {
			c.cmds = append(c.cmds, req)
		}
		a.mu.Unlock()
		writeJSON(w, map[string]any{"ok": true, "id": req.ID})

	case "output":
		a.mu.Lock()
		var out []agentResult
		if c := a.agents[id]; c != nil {
			out = append(out, c.results...)
		}
		a.mu.Unlock()
		writeJSON(w, out)

	default:
		http.NotFound(w, r)
	}
}

// hLinuxAgent hands the Linux live helper to the initrd hook, which installs it
// in the live system's writable overlay before the system starts.
func (a *App) hLinuxAgent(w http.ResponseWriter, r *http.Request) {
	bin := linuxAgent64
	if r.URL.Query().Get("arch") == "arm64" {
		bin = linuxAgentARM64
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(bin)))
	w.Write(bin)
}

// hAgentEXE hands a WinPE helper to iPXE, which wimboot puts into
// X:\Windows\System32. The 32-bit variant is requested with ?arch=i386; both are
// injected and install.bat starts the one matching Windows PE.
func (a *App) hAgentEXE(w http.ResponseWriter, r *http.Request) {
	agent := agentEXE64
	if r.URL.Query().Get("arch") == "i386" {
		agent = agentEXE32
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(agent)))
	w.Write(agent)
}
