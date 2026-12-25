package main

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// A folder instead of an ISO. Some people already have an installer unpacked
// (a Windows DVD copied to a folder, a Linux live tree) and do not want to build
// an ISO from it. isoFS can stand on a host folder: the same lookup, list and
// reader calls then read the folder, so HTTP, SMB, NFS and the Windows Setup
// code need no changes. What a folder cannot do is anything that needs the ISO
// as one file (a RAM download of the whole ISO, memdisk, iSCSI, NixOS).

// openDirTree opens a host folder as an image tree.
func openDirTree(dir string) (*isoFS, error) {
	st, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, errors.New("not a folder: " + dir)
	}
	if _, err := os.ReadDir(dir); err != nil {
		return nil, err
	}
	return &isoFS{root: filepath.Clean(dir), Label: filepath.Base(dir), modTime: st.ModTime(), cache: map[uint32][]isoEntry{}}, nil
}

// isFolder reports whether this tree is a host folder rather than an ISO file.
func (i *isoFS) isFolder() bool { return i != nil && i.root != "" }

// close releases the ISO file; a folder holds nothing open.
func (i *isoFS) close() {
	if i != nil && i.f != nil {
		i.f.Close()
	}
}

// dirTreeSize adds up the file sizes in a folder, so the image list can show
// how big it is. Unreadable parts are skipped.
func dirTreeSize(dir string) int64 {
	var total int64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

func hostEntry(name, host string, st fs.FileInfo) isoEntry {
	e := isoEntry{name: name, host: host, dir: st.IsDir()}
	if !e.dir {
		e.size = st.Size()
	}
	return e
}

// dirChild finds one child of a folder. The exact name is tried first; on a
// case-sensitive file system the name is then compared without case, because
// install media refers to files in any case (SOURCES\BOOT.WIM).
func dirChild(dir, name string) (isoEntry, bool) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return isoEntry{}, false
	}
	p := filepath.Join(dir, name)
	if st, err := os.Stat(p); err == nil && (st.IsDir() || st.Mode().IsRegular()) {
		if real := realName(dir, name); real != "" {
			return hostEntry(real, p, st), true
		}
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return isoEntry{}, false
	}
	for _, d := range ents {
		if strings.EqualFold(d.Name(), name) {
			cp := filepath.Join(dir, d.Name())
			if st, err := os.Stat(cp); err == nil && (st.IsDir() || st.Mode().IsRegular()) {
				return hostEntry(d.Name(), cp, st), true
			}
		}
	}
	return isoEntry{}, false
}

// realName returns name as the folder spells it, or name itself when the
// listing cannot say. It only matters for the entry's displayed name.
func realName(dir, name string) string { return name }

func (i *isoFS) lookupDir(p string) (isoEntry, bool) {
	cur := isoEntry{host: i.root, dir: true}
	for _, part := range strings.Split(strings.Trim(strings.ReplaceAll(p, `\`, "/"), "/"), "/") {
		if part == "" || part == "." {
			continue
		}
		if !cur.dir {
			return isoEntry{}, false
		}
		next, ok := dirChild(cur.host, part)
		if !ok {
			return isoEntry{}, false
		}
		cur = next
	}
	return cur, true
}

// dirChildren lists a folder's files and sub-folders.
func dirChildren(e isoEntry) []isoEntry {
	ents, err := os.ReadDir(e.host)
	if err != nil {
		return nil
	}
	out := make([]isoEntry, 0, len(ents))
	for _, d := range ents {
		p := filepath.Join(e.host, d.Name())
		st, err := os.Stat(p) // follows links
		if err != nil || !(st.IsDir() || st.Mode().IsRegular()) {
			continue
		}
		out = append(out, hostEntry(d.Name(), p, st))
	}
	sort.Slice(out, func(a, b int) bool { return strings.ToLower(out[a].name) < strings.ToLower(out[b].name) })
	return out
}

// hostFile reads one file of a folder. It opens the file for every ReadAt and
// closes it again, so serving thousands of files never leaves handles behind
// (the callers of reader never close what they get).
type hostFile struct {
	path string
	size int64
	off  int64
}

func (h *hostFile) ReadAt(p []byte, off int64) (int, error) {
	if off >= h.size {
		return 0, io.EOF
	}
	f, err := os.Open(h.path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	if max := h.size - off; int64(len(p)) > max {
		p = p[:max]
		n, err := f.ReadAt(p, off)
		if err == nil {
			err = io.EOF
		}
		return n, err
	}
	return f.ReadAt(p, off)
}

func (h *hostFile) Read(p []byte) (int, error) {
	n, err := h.ReadAt(p, h.off)
	h.off += int64(n)
	if n > 0 && err == io.EOF {
		err = nil
	}
	return n, err
}

func (h *hostFile) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += h.off
	case io.SeekEnd:
		offset += h.size
	default:
		return 0, errors.New("bad whence")
	}
	if offset < 0 {
		return 0, errors.New("negative seek")
	}
	h.off = offset
	return offset, nil
}

func hostModTime(e isoEntry, fallback time.Time) time.Time {
	if e.host != "" {
		if st, err := os.Stat(e.host); err == nil {
			return st.ModTime()
		}
	}
	return fallback
}

// folderBootable says whether a recipe found in a folder can actually boot
// without the ISO file. It returns the reason when it cannot.
func folderBootable(rc Recipe) (bool, string) {
	switch rc.Mode {
	case "wimboot", "winnt32":
		return true, ""
	case "linux":
		if rc.DebLoop {
			return false, "The Debian installer attaches the ISO file as a disk, so it needs the ISO."
		}
		if rc.NixLoop {
			return false, rc.Distro + " attaches the ISO file as a disk, so it needs the ISO."
		}
		if rc.PVE {
			return false, "Proxmox VE's installer mounts the ISO file itself, so it needs the ISO."
		}
		if rc.NFSArgs != "" || rc.SMBArgs != "" || !strings.Contains(rc.Args, "{ISO}") {
			return true, ""
		}
		return false, "This Linux needs the ISO file in one piece (it downloads it into RAM). Use the ISO instead of a folder."
	}
	return false, "This kind of image needs the ISO file in one piece. Use the ISO instead of a folder."
}
