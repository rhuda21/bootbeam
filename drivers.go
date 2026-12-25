package main

// Driver folders for Windows images. Every sub-folder of <data>/drivers is a
// "set" (for example Intel-NIC-Win10-x64). Selected sets are:
//   - pushed into Windows PE by wimboot (for both wimboot and winnt32 images),
//     copied to X:\bootbeam-drivers and loaded with drvload, so the network
//     card and disks work during Setup;
//   - named as driver paths in Setup's answer file for wimboot images, so
//     Setup also installs them into the Windows it installs. XP/2003 winnt32
//     images only receive them in the Windows PE that runs winnt32.

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

const (
	// wimboot's virtual disk holds at most 63 files (VDISK_MAX_FILES). Keep
	// room for the other injected files: winpeshl.ini, install.bat, both
	// winpeagent copies, the WIM loader files, wimboot's extracted bootmgr.exe
	// and the two unattend files.
	driverMaxFiles = 48
	driverMaxBytes = 96 << 20
	driverPEDir    = `X:\bootbeam-drivers`
)

// Only these file types are pushed into Windows PE.
var driverExt = map[string]bool{".inf": true, ".sys": true, ".cat": true, ".dll": true, ".bin": true, ".mui": true, ".dat": true, ".cab": true, ".ini": true, ".txt": true}

// Names wimboot already injects or needs; a driver file must not replace them.
var driverReserved = map[string]bool{
	"install.bat": true, "winpeshl.ini": true, "winpeagent.exe": true, "winpeagent32.exe": true,
	"bootmgr": true, "bootmgr.exe": true, "bcd": true, "boot.sdi": true, "boot.wim": true,
	unattendBIOS: true, unattendUEFI: true,
}

type driverSet struct {
	Name  string `json:"name"`
	Infs  int    `json:"infs"`
	Dirs  int    `json:"dirs"`
	Files int    `json:"files"`
	Size  int64  `json:"size"`
}

type driverFile struct {
	Rel  string // slash path below the drivers folder
	Name string // file name
	Size int64
}

type driverGroup struct {
	Set   string
	Dir   string // X:\bootbeam-drivers\dN inside Windows PE
	Files []driverFile
	Infs  []string
}

type driverPlan struct {
	Groups  []driverGroup
	Bytes   int64
	Files   int
	Skipped []string
}

func (a *App) driversDir() string { return filepath.Join(a.dir, "drivers") }

func goodDriverName(n string) bool {
	if n == "" {
		return false
	}
	for _, r := range n {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

// driverDirs lists, for one set, every folder that holds an .inf together with
// the regular files directly inside it.
func driverDirs(root, set string) (map[string][]fs.FileInfo, []string) {
	dirs := map[string][]fs.FileInfo{}
	var order []string
	base := filepath.Join(root, set)
	filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		entries, err := os.ReadDir(p)
		if err != nil {
			return nil
		}
		var files []fs.FileInfo
		hasInf := false
		for _, e := range entries {
			if !e.Type().IsRegular() {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			files = append(files, info)
			if strings.EqualFold(filepath.Ext(e.Name()), ".inf") {
				hasInf = true
			}
		}
		if hasInf {
			rel, _ := filepath.Rel(root, p)
			dirs[rel] = files
			order = append(order, rel)
		}
		return nil
	})
	sort.Strings(order)
	return dirs, order
}

// scanDriverSets reads the drivers folder. A missing folder is created so the
// page can tell the user where to put drivers.
func (a *App) scanDriverSets() []driverSet {
	root := a.driversDir()
	os.MkdirAll(root, 0o755)
	entries, _ := os.ReadDir(root)
	out := []driverSet{}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dirs, order := driverDirs(root, e.Name())
		s := driverSet{Name: e.Name(), Dirs: len(order)}
		for _, rel := range order {
			for _, f := range dirs[rel] {
				s.Files++
				s.Size += f.Size()
				if strings.EqualFold(filepath.Ext(f.Name()), ".inf") {
					s.Infs++
				}
			}
		}
		if s.Infs > 0 {
			out = append(out, s)
		}
	}
	return out
}

// selectedDriverSets resolves the saved choice against what is on disk.
func (a *App) selectedDriverSets(sets []driverSet) []string {
	a.mu.Lock()
	all, chosen := a.st.Config.DriversAll, append([]string(nil), a.st.Config.Drivers...)
	a.mu.Unlock()
	have := map[string]bool{}
	for _, s := range sets {
		have[s.Name] = true
	}
	var out []string
	if all {
		for _, s := range sets {
			out = append(out, s.Name)
		}
		return out
	}
	for _, n := range chosen {
		if have[n] {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// buildDriverPlan decides which files go into Windows PE. Files are flattened
// into one folder inside the PE image, so a folder that would clash with an
// earlier one (same file name) is left out, and the totals are capped.
func (a *App) buildDriverPlan(selected []string) driverPlan {
	var plan driverPlan
	root := a.driversDir()
	used := map[string]string{}
	for _, set := range selected {
		dirs, order := driverDirs(root, set)
		for _, rel := range order {
			var g driverGroup
			g.Set = set
			var bytes int64
			reason := ""
			for _, f := range dirs[rel] {
				name := f.Name()
				ext := strings.ToLower(filepath.Ext(name))
				if !driverExt[ext] {
					continue
				}
				if !goodDriverName(name) {
					reason = "file name " + name + " has characters Windows PE cannot receive"
					break
				}
				// wimboot stores injected files in a 31-character name field.
				if len(name) > 31 {
					reason = "file name " + name + " is longer than Windows PE can receive (31 characters)"
					break
				}
				if driverReserved[strings.ToLower(name)] {
					reason = "file name " + name + " is reserved"
					break
				}
				if other, dup := used[strings.ToLower(name)]; dup {
					reason = "file name " + name + " is already used by " + other
					break
				}
				g.Files = append(g.Files, driverFile{Rel: filepath.ToSlash(filepath.Join(rel, name)), Name: name, Size: f.Size()})
				bytes += f.Size()
				if ext == ".inf" {
					g.Infs = append(g.Infs, name)
				}
			}
			label := filepath.ToSlash(rel)
			switch {
			case reason != "":
				plan.Skipped = append(plan.Skipped, label+": "+reason)
				continue
			case len(g.Infs) == 0:
				continue
			case plan.Files+len(g.Files) > driverMaxFiles || plan.Bytes+bytes > driverMaxBytes:
				plan.Skipped = append(plan.Skipped, label+": too large to send to Windows PE (limit "+fmt.Sprint(driverMaxFiles)+" files, "+fmt.Sprint(driverMaxBytes>>20)+" MB)")
				continue
			}
			for _, f := range g.Files {
				used[strings.ToLower(f.Name)] = label
			}
			g.Dir = fmt.Sprintf(`%s\d%d`, driverPEDir, len(plan.Groups)+1)
			plan.Groups = append(plan.Groups, g)
			plan.Files += len(g.Files)
			plan.Bytes += bytes
		}
	}
	return plan
}

// driverPlanFor returns the plan for an image, or nil when it uses no drivers.
// Both wimboot and winnt32 boot Windows PE through wimboot, so both can have
// the selected folders injected and loaded before wpeinit.
func (a *App) driverPlanFor(im *Image) *driverPlan {
	if im == nil || (im.Mode != "wimboot" && im.Mode != "winnt32") || !im.Drivers {
		return nil
	}
	sel := a.selectedDriverSets(a.scanDriverSets())
	if len(sel) == 0 {
		return nil
	}
	p := a.buildDriverPlan(sel)
	if len(p.Groups) == 0 {
		return nil
	}
	return &p
}

func (p *driverPlan) peDirs() []string {
	if p == nil {
		return nil
	}
	out := make([]string, 0, len(p.Groups))
	for _, g := range p.Groups {
		out = append(out, g.Dir)
	}
	return out
}

// writeDriverFetch adds the iPXE lines that hand the driver files to wimboot.
// Each file is named twice, like the other injected files (see writeImageBoot).
func (p *driverPlan) writeFetch(b *strings.Builder, base string) {
	if p == nil {
		return
	}
	for _, g := range p.Groups {
		for _, f := range g.Files {
			segs := strings.Split(f.Rel, "/")
			for i := range segs {
				segs[i] = url.PathEscape(segs[i])
			}
			fmt.Fprintf(b, "imgfetch --name %s %s/drivers/%s %s || goto failed\n", f.Name, base, strings.Join(segs, "/"), f.Name)
		}
	}
}

// writeBatch adds the install.bat lines that copy the files into folders and
// load them. It runs before the network is started, so a network card driver
// is in place when Windows PE brings the network up.
func (p *driverPlan) writeBatch(b *strings.Builder) {
	if p == nil {
		return
	}
	fmt.Fprintf(b, "echo Bootbeam: loading %d driver folder(s)...\r\n", len(p.Groups))
	fmt.Fprintf(b, "mkdir \"%s\" >nul 2>&1\r\n", driverPEDir)
	for _, g := range p.Groups {
		fmt.Fprintf(b, "mkdir \"%s\" >nul 2>&1\r\n", g.Dir)
		for i := 0; i < len(g.Files); i += 30 {
			end := i + 30
			if end > len(g.Files) {
				end = len(g.Files)
			}
			names := make([]string, 0, 30)
			for _, f := range g.Files[i:end] {
				names = append(names, f.Name)
			}
			fmt.Fprintf(b, "for %%%%F in (%s) do copy /y \"%%SystemRoot%%\\System32\\%%%%F\" \"%s\\\" >nul 2>&1\r\n", strings.Join(names, " "), g.Dir)
		}
		for _, inf := range g.Infs {
			fmt.Fprintf(b, "drvload \"%s\\%s\" >nul 2>&1\r\n", g.Dir, inf)
		}
	}
}

// ---- web API ----

func (a *App) hDrivers(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var req struct {
			All      bool     `json:"all"`
			Selected []string `json:"selected"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		have := map[string]bool{}
		for _, s := range a.scanDriverSets() {
			have[s.Name] = true
		}
		var keep []string
		seen := map[string]bool{}
		for _, n := range req.Selected {
			if have[n] && !seen[n] {
				seen[n] = true
				keep = append(keep, n)
			}
		}
		sort.Strings(keep)
		a.mu.Lock()
		a.st.Config.DriversAll = req.All
		a.st.Config.Drivers = keep
		a.saveLocked()
		a.mu.Unlock()
		a.notify()
	} else if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	sets := a.scanDriverSets()
	sel := a.selectedDriverSets(sets)
	plan := a.buildDriverPlan(sel)
	a.mu.Lock()
	all := a.st.Config.DriversAll
	a.mu.Unlock()
	if sel == nil {
		sel = []string{}
	}
	if plan.Skipped == nil {
		plan.Skipped = []string{}
	}
	writeJSON(w, map[string]any{
		"dir": a.driversDir(), "sets": sets, "selected": sel, "all": all,
		"plan":   map[string]any{"folders": len(plan.Groups), "files": plan.Files, "bytes": plan.Bytes, "skipped": plan.Skipped},
		"limits": map[string]any{"files": driverMaxFiles, "bytes": driverMaxBytes},
	})
}

// /drivers/<set>/<path> : the driver files, fetched by iPXE for wimboot.
func (a *App) hDriverFile(w http.ResponseWriter, r *http.Request) {
	rel := path.Clean("/" + strings.TrimPrefix(r.URL.Path, "/drivers/"))
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" || strings.Contains(rel, "..") {
		http.NotFound(w, r)
		return
	}
	root, err := filepath.EvalSymlinks(a.driversDir())
	if err != nil {
		http.NotFound(w, r)
		return
	}
	full, err := filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil || !strings.HasPrefix(full, root+string(os.PathSeparator)) {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(full)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	http.ServeContent(w, r, filepath.Base(full), st.ModTime(), f)
}
