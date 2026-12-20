package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// version is set at build time (-ldflags "-X main.version=v1.2.3"). A plain
// "go build" is a development build.
var version = "dev"

// updateAPI is where the newest release is looked up. Only the version number
// and a link are read; nothing is downloaded or installed.
var updateAPI = "https://api.github.com/repos/rhuda21/bootbeam/releases/latest"

// updateInfo is what the dashboard shows on the Settings page.
type updateInfo struct {
	Current   string    `json:"current"`
	Latest    string    `json:"latest,omitempty"`
	URL       string    `json:"url,omitempty"`
	Notes     string    `json:"notes,omitempty"`
	Available bool      `json:"available"`
	Checked   time.Time `json:"checked,omitempty"`
	Error     string    `json:"error,omitempty"`
	Auto      bool      `json:"auto"`
}

// parseVersion reads v1.2.3 or 1.2.3 (anything after a - or + is ignored).
func parseVersion(s string) ([3]int, bool) {
	var v [3]int
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if s == "" || len(parts) > 3 {
		return v, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

// newerVersion reports whether latest is a higher release than current.
// A development build or an unreadable version is never "behind".
func newerVersion(current, latest string) bool {
	c, ok1 := parseVersion(current)
	l, ok2 := parseVersion(latest)
	if !ok1 || !ok2 {
		return false
	}
	for i := range c {
		if l[i] != c[i] {
			return l[i] > c[i]
		}
	}
	return false
}

// checkUpdate asks GitHub for the latest release and remembers the answer.
func (a *App) checkUpdate() updateInfo {
	info := updateInfo{Current: version, Checked: time.Now()}
	req, err := http.NewRequest(http.MethodGet, updateAPI, nil)
	if err == nil {
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "Bootbeam/"+version)
		var res *http.Response
		res, err = (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err == nil {
			defer res.Body.Close()
			if res.StatusCode == http.StatusNotFound {
				err = fmt.Errorf("no release has been published yet")
			} else if res.StatusCode != http.StatusOK {
				err = fmt.Errorf("GitHub answered %s", res.Status)
			} else {
				var rel struct {
					Tag        string `json:"tag_name"`
					URL        string `json:"html_url"`
					Body       string `json:"body"`
					Prerelease bool   `json:"prerelease"`
					Draft      bool   `json:"draft"`
				}
				if err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&rel); err == nil {
					info.Latest = rel.Tag
					if strings.HasPrefix(rel.URL, "https://github.com/") {
						info.URL = rel.URL
					}
					if len(rel.Body) > 1500 {
						rel.Body = rel.Body[:1500] + "..."
					}
					info.Notes = rel.Body
					info.Available = !rel.Prerelease && !rel.Draft && newerVersion(version, rel.Tag)
				}
			}
		}
	}
	if err != nil {
		info.Error = "could not check: " + err.Error()
	}
	a.mu.Lock()
	a.upd = info
	a.mu.Unlock()
	a.notify()
	return info
}

func (a *App) updateSnapshot() updateInfo {
	a.mu.Lock()
	defer a.mu.Unlock()
	info := a.upd
	info.Current = version
	info.Auto = !a.st.Config.NoUpdateCheck
	return info
}

// startUpdateCheck looks for a new release once, shortly after start-up.
func (a *App) startUpdateCheck() {
	a.mu.Lock()
	off := a.st.Config.NoUpdateCheck
	a.mu.Unlock()
	if off || version == "dev" {
		return
	}
	go func() {
		time.Sleep(10 * time.Second)
		a.checkUpdate()
	}()
}

// hUpdate: GET returns the last answer; POST {"auto":bool} changes whether
// Bootbeam checks at start-up.
func (a *App) hUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var req struct {
			Auto *bool `json:"auto"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&req); err != nil || req.Auto == nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		a.mu.Lock()
		a.st.Config.NoUpdateCheck = !*req.Auto
		a.saveLocked()
		a.mu.Unlock()
	}
	writeJSON(w, a.updateSnapshot())
}

// hUpdateCheck looks for a new release now (the Check button).
func (a *App) hUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	a.checkUpdate()
	writeJSON(w, a.updateSnapshot())
}
