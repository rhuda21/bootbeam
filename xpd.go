package main

// Windows 2000/XP/2003 Setup media ship their network and storage drivers as
// compressed files (I386\*.in_/*.sy_ for 32-bit media and AMD64\*.in_/*.sy_
// for 64-bit media, plus the files inside DRIVER.CAB and SP*.CAB). Bootbeam
// reads those on the server and packs the INFs and SYS files into one small,
// uncompressed cabinet that wimboot puts into Windows PE before it starts.
// install.bat unpacks it with PE's own expand.exe and runs drvload before
// wpeinit, so Windows PE gets the ISO's drivers even when its own driver store
// has no working network driver. Nothing is added to the XP/2003 files that
// winnt32 copies to the hard disk.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf16"
)

const xpdCabName = "bootbeam-xpd.cab"

// xpdMedia is the part of an ISO image the driver builder reads. isoXPDMedia
// is the real implementation; tests supply an in-memory one.
type xpdMedia interface {
	list() []string
	open(name string) (io.ReaderAt, error)
	read(name string, max int) ([]byte, error)
}

// xpdISODir is the Setup directory on Windows 2000/XP/2003 media: I386 for
// 32-bit media, AMD64 for Windows XP Professional x64 and Server 2003 x64.
func xpdISODir(arch string) string {
	if arch == "amd64" {
		return "amd64"
	}
	return "i386"
}

type isoXPDMedia struct {
	iso *isoFS
	dir string
}

func (m isoXPDMedia) dirName() string {
	if m.dir == "" {
		return "i386"
	}
	return m.dir
}

func (m isoXPDMedia) list() []string { return m.iso.list(m.dirName()) }

func (m isoXPDMedia) open(name string) (io.ReaderAt, error) {
	e, ok := m.iso.lookup(m.dirName() + "/" + name)
	if !ok || e.dir {
		return nil, os.ErrNotExist
	}
	r, err := m.iso.reader(e)
	if err != nil {
		return nil, err
	}
	if ra, ok := r.(io.ReaderAt); ok {
		return ra, nil
	}
	return &seekReaderAt{r: r}, nil
}

func (m isoXPDMedia) read(name string, max int) ([]byte, error) {
	e, ok := m.iso.lookup(m.dirName() + "/" + name)
	if !ok || e.dir {
		return nil, os.ErrNotExist
	}
	if e.length() > int64(max) {
		return nil, fmt.Errorf("%s is larger than %d bytes", name, max)
	}
	r, err := m.iso.reader(e)
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(r, int64(max)+1))
	if err != nil {
		return nil, err
	}
	if len(b) > max {
		return nil, fmt.Errorf("%s is larger than %d bytes", name, max)
	}
	return b, nil
}

// seekReaderAt adapts a seekable image reader to io.ReaderAt for openCab.
// The driver builder uses it from a single goroutine at a time.
type seekReaderAt struct{ r io.ReadSeeker }

func (s *seekReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if _, err := s.r.Seek(off, io.SeekStart); err != nil {
		return 0, err
	}
	n, err := io.ReadFull(s.r, p)
	if err == io.ErrUnexpectedEOF {
		err = io.EOF
	}
	return n, err
}

type xpdBundle struct {
	Cab   []byte
	Files int
	Infs  int
	Sys   int
	Bytes int
	// Skipped lists media files that could not be read; the bundle is still
	// useful when one of them is damaged.
	Skipped []string
}

type xpdCacheEntry struct {
	key    string
	bundle *xpdBundle
}

type xpdInfSource struct {
	name   string // file name in I386 or AMD64, as listed by the ISO
	out    string // lower-case .inf name in the bundle
	packed bool
}

const (
	xpdMaxInfSize = 4 << 20
	xpdMaxSysSize = 64 << 20
)

var xpdDriverClasses = map[string]bool{"net": true, "scsiadapter": true, "hdc": true}

func xpdExt(name string) string { return strings.ToLower(name) }

// decodeXPDText turns an INF's bytes into text. XP/2003 INFs are normally
// plain ASCII, but some are UTF-16 with a BOM.
func decodeXPDText(data []byte) string {
	if len(data) >= 2 {
		switch {
		case data[0] == 0xFF && data[1] == 0xFE:
			return decodeXPDUTF16(data[2:], binary.LittleEndian)
		case data[0] == 0xFE && data[1] == 0xFF:
			return decodeXPDUTF16(data[2:], binary.BigEndian)
		}
	}
	if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		return string(data[3:])
	}
	if len(data) >= 8 && len(data)%2 == 0 {
		limit := len(data)
		if limit > 64 {
			limit = 64
		}
		zeros := 0
		for i := 1; i < limit; i += 2 {
			if data[i] == 0 {
				zeros++
			}
		}
		if zeros >= limit/4 {
			return decodeXPDUTF16(data, binary.LittleEndian)
		}
	}
	return string(data)
}

func decodeXPDUTF16(data []byte, order binary.ByteOrder) string {
	if len(data) < 2 {
		return ""
	}
	u := make([]uint16, 0, len(data)/2)
	for i := 0; i+1 < len(data); i += 2 {
		u = append(u, order.Uint16(data[i:]))
	}
	return string(utf16.Decode(u))
}

// stripXPDComment removes an INF ';' comment that is not inside quotes.
func stripXPDComment(s string) string {
	quoted := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			quoted = !quoted
		case ';':
			if !quoted {
				return s[:i]
			}
		}
	}
	return s
}

// parseXPDInf returns the INF's [Version] Class (lower case) and every .sys
// file named by a ServiceBinary= line, in base-name lower case.
func parseXPDInf(data []byte) (class string, sysNames []string) {
	text := decodeXPDText(data)
	section := ""
	seen := map[string]bool{}
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			if end := strings.IndexByte(line, ']'); end > 0 {
				section = strings.ToLower(strings.TrimSpace(line[1:end]))
			}
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq < 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(line[:eq]))
		val := strings.TrimSpace(stripXPDComment(line[eq+1:]))
		val = strings.Trim(strings.TrimSpace(val), `"`)
		val = strings.TrimSpace(val)
		switch key {
		case "class":
			if section == "version" && class == "" {
				class = strings.ToLower(val)
			}
		case "servicebinary":
			name := val
			if i := strings.LastIndexAny(name, `\/`); i >= 0 {
				name = name[i+1:]
			}
			name = strings.ToLower(strings.Trim(strings.TrimSpace(name), `"`))
			if strings.HasSuffix(name, ".sys") && goodDriverName(name) && !seen[name] {
				seen[name] = true
				sysNames = append(sysNames, name)
			}
		}
	}
	sort.Strings(sysNames)
	return class, sysNames
}

// buildXPDBundleFrom scans the ISO's Setup tree (I386 or AMD64) and builds one
// store-type CAB with the INFs and SYS files for the Net, SCSIAdapter and HDC
// classes. When the same SYS exists in several places, SP*.CAB wins over
// DRIVER.CAB, which wins over loose *.sy_/*.sys, like the old expand order.
func buildXPDBundleFrom(m xpdMedia) (*xpdBundle, error) {
	names := m.list()
	if len(names) == 0 {
		return nil, errors.New("the ISO has no Windows 2000/XP/2003 Setup directory (I386 or AMD64)")
	}
	b := &xpdBundle{}
	skip := func(format string, args ...any) {
		b.Skipped = append(b.Skipped, fmt.Sprintf(format, args...))
	}

	// Collect the INFs. Packed .in_ files are read first, then loose .inf files
	// may replace a same-named entry.
	var packedInfs, looseInfs []xpdInfSource
	cabNames := map[string]string{} // lower name -> actual name
	var spCabs []string
	for _, n := range names {
		ln := xpdExt(n)
		cabNames[ln] = n
		switch {
		case strings.HasSuffix(ln, ".in_"):
			packedInfs = append(packedInfs, xpdInfSource{name: n, out: strings.TrimSuffix(ln, ".in_") + ".inf", packed: true})
		case strings.HasSuffix(ln, ".inf"):
			looseInfs = append(looseInfs, xpdInfSource{name: n, out: ln})
		}
		if strings.HasPrefix(ln, "sp") && strings.HasSuffix(ln, ".cab") && goodDriverName(ln) {
			spCabs = append(spCabs, n)
		}
	}
	sort.Slice(packedInfs, func(i, j int) bool { return packedInfs[i].out < packedInfs[j].out })
	sort.Slice(looseInfs, func(i, j int) bool { return looseInfs[i].out < looseInfs[j].out })
	sort.Slice(spCabs, func(i, j int) bool { return xpdExt(spCabs[i]) < xpdExt(spCabs[j]) })

	wanted := map[string]bool{}
	infData := map[string][]byte{}
	infSys := map[string][]string{}
	addInf := func(src xpdInfSource) {
		var data []byte
		var err error
		if src.packed {
			ra, oerr := m.open(src.name)
			if oerr != nil {
				skip("%s: %v", src.name, oerr)
				return
			}
			e, cerr := cabReadSingle(ra)
			if cerr != nil {
				skip("%s: %v", src.name, cerr)
				return
			}
			data = e.Data
		} else {
			data, err = m.read(src.name, xpdMaxInfSize)
			if err != nil {
				skip("%s: %v", src.name, err)
				return
			}
		}
		class, sys := parseXPDInf(data)
		if !xpdDriverClasses[class] || len(sys) == 0 {
			return
		}
		if !goodDriverName(src.out) || len(src.out) > 60 {
			skip("%s: unusable INF file name", src.name)
			return
		}
		infData[src.out] = data
		infSys[src.out] = sys
		for _, s := range sys {
			wanted[s] = true
		}
	}
	for _, src := range packedInfs {
		addInf(src)
	}
	for _, src := range looseInfs {
		addInf(src)
	}
	if len(infData) == 0 {
		return nil, errors.New("the ISO has no Windows 2000/XP/2003 network or storage driver INFs")
	}

	resolved := map[string][]byte{}
	extractFromCab := func(cabName string, overwrite bool) {
		ra, err := m.open(cabName)
		if err != nil {
			skip("%s: %v", cabName, err)
			return
		}
		c, err := openCab(ra)
		if err != nil {
			skip("%s: %v", cabName, err)
			return
		}
		want := map[string]bool{}
		for _, f := range c.files {
			key := xpdExt(f.Name)
			if !wanted[key] || !goodDriverName(key) {
				continue
			}
			if !overwrite {
				if _, ok := resolved[key]; ok {
					continue
				}
			}
			want[key] = true
		}
		if len(want) == 0 {
			return
		}
		got, err := c.extract(want)
		if err != nil {
			skip("%s: %v", cabName, err)
			return
		}
		for k, e := range got {
			resolved[k] = e.Data
		}
	}

	// SP2/SP3.CAB carry updated inbox drivers and win over DRIVER.CAB.
	for _, name := range spCabs {
		extractFromCab(name, true)
	}
	if name, ok := cabNames["driver.cab"]; ok {
		extractFromCab(name, false)
	}
	// Loose .sy_ (or uncompressed .sys) files are the oldest copies; use them
	// only for drivers found in none of the cabinets above.
	looseSys := append([]string(nil), names...)
	sort.Slice(looseSys, func(i, j int) bool { return xpdExt(looseSys[i]) < xpdExt(looseSys[j]) })
	for _, n := range looseSys {
		ln := xpdExt(n)
		if strings.HasSuffix(ln, ".sys") {
			target := ln
			if !wanted[target] || !goodDriverName(target) {
				continue
			}
			if _, ok := resolved[target]; ok {
				continue
			}
			data, err := m.read(n, xpdMaxSysSize)
			if err != nil {
				skip("%s: %v", n, err)
				continue
			}
			resolved[target] = data
			continue
		}
		if !strings.HasSuffix(ln, ".sy_") {
			continue
		}
		target := strings.TrimSuffix(ln, ".sy_") + ".sys"
		if !wanted[target] || !goodDriverName(target) {
			continue
		}
		if _, ok := resolved[target]; ok {
			continue
		}
		ra, err := m.open(n)
		if err != nil {
			skip("%s: %v", n, err)
			continue
		}
		e, err := cabReadSingle(ra)
		if err != nil {
			skip("%s: %v", n, err)
			continue
		}
		resolved[target] = e.Data
	}

	// Drop INFs whose driver files could not be found anywhere on the media,
	// and SYS files no remaining INF refers to (for example one left behind
	// when a loose INF replaced a same-named packed INF).
	used := map[string]bool{}
	for inf, sys := range infSys {
		have := false
		for _, s := range sys {
			if _, ok := resolved[s]; ok {
				have = true
				used[s] = true
			}
		}
		if !have {
			delete(infData, inf)
		}
	}
	for name := range resolved {
		if !used[name] {
			delete(resolved, name)
		}
	}
	if len(infData) == 0 || len(resolved) == 0 {
		return nil, errors.New("the ISO has no usable Windows 2000/XP/2003 network or storage drivers")
	}

	files := make([]cabWriteFile, 0, len(infData)+len(resolved))
	for name, data := range infData {
		files = append(files, cabWriteFile{Name: name, Data: data})
	}
	for name, data := range resolved {
		files = append(files, cabWriteFile{Name: name, Data: data})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	for _, f := range files {
		b.Bytes += len(f.Data)
	}
	cab, err := buildStoreCab(files)
	if err != nil {
		return nil, err
	}
	b.Cab = cab
	b.Files = len(files)
	b.Infs = len(infData)
	b.Sys = len(resolved)
	return b, nil
}

// xpdBundleFor returns the cached driver bundle for an image, building it
// from the ISO the first time. The key includes the ISO's path, size and
// modification time, so a replaced ISO is rebuilt.
func (a *App) xpdBundleFor(im *Image, iso *isoFS) (*xpdBundle, error) {
	if im == nil || !im.XPDrivers || !xpDriversAllowed(im) {
		return nil, errors.New("the ISO's own drivers are not enabled for this image")
	}
	if iso == nil {
		return nil, errors.New("cannot open the image's ISO")
	}
	st, err := os.Stat(im.Path)
	if err != nil {
		return nil, err
	}
	dir := xpdISODir(im.Arch)
	key := fmt.Sprintf("%s|%s|%d|%d", filepath.Clean(im.Path), dir, st.ModTime().UnixNano(), st.Size())

	a.xpdMu.Lock()
	defer a.xpdMu.Unlock()
	if a.xpdCache != nil {
		if e := a.xpdCache[im.ID]; e != nil && e.key == key {
			return e.bundle, nil
		}
	}
	bundle, err := buildXPDBundleFrom(isoXPDMedia{iso: iso, dir: dir})
	if err != nil {
		return nil, err
	}
	if a.xpdCache == nil {
		a.xpdCache = map[string]*xpdCacheEntry{}
	}
	a.xpdCache[im.ID] = &xpdCacheEntry{key: key, bundle: bundle}
	if len(bundle.Skipped) > 0 {
		log.Printf("XP drivers: %s: skipped %d unreadable file(s): %s", im.Name, len(bundle.Skipped), strings.Join(bundle.Skipped, "; "))
	}
	log.Printf("XP drivers: %s: bundled %d files (%d INFs, %d SYS, %d bytes) into %s", im.Name, bundle.Files, bundle.Infs, bundle.Sys, bundle.Bytes, xpdCabName)
	return bundle, nil
}

// xpdForget drops an image's cached driver bundle when the image is deleted.
func (a *App) xpdForget(id string) {
	a.xpdMu.Lock()
	delete(a.xpdCache, id)
	a.xpdMu.Unlock()
}
