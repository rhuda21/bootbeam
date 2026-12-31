package main

import (
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// OverlayInfo is one client's writable copy-on-write layer shown on the Disks
// page.
type OverlayInfo struct {
	MAC           string    `json:"mac"`
	ChangedBlocks uint64    `json:"changedBlocks"`
	ChangedBytes  int64     `json:"changedBytes"`
	InUse         bool      `json:"inUse"`
	Busy          bool      `json:"busy,omitempty"`
	Modified      time.Time `json:"modified"`
	// Card is the network card this computer boots from, when known.
	Card string `json:"card,omitempty"`
}

// DiskView is a disk together with its stored client overlays. It is used for
// status and API responses so the stored Disk type stays free of derived data.
type DiskView struct {
	*Disk
	Overlays []OverlayInfo `json:"overlays,omitempty"`
	// Assigned lists the computers this disk is assigned to that have no
	// overlay yet. They can be prepared before their first start.
	Assigned []OverlayInfo `json:"assigned,omitempty"`
}

func normalizeOverlayMAC(value string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(value))
	if len(s) == 12 {
		for _, r := range s {
			if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
				return "", false
			}
		}
		return s, true
	}
	if mac, err := net.ParseMAC(s); err == nil && len(mac) == 6 {
		return hex.EncodeToString(mac), true
	}
	return "", false
}

func overlayFileMAC(name string) (string, bool) {
	if !strings.EqualFold(filepath.Ext(name), ".cow") {
		return "", false
	}
	base := strings.TrimSuffix(name, filepath.Ext(name))
	if len(base) != 12 {
		return "", false
	}
	return normalizeOverlayMAC(base)
}

func inspectCOWOverlay(path string, size int64) (uint64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	_, _, bitmap, _, err := readCOWLayout(f, size)
	if err != nil {
		return 0, err
	}
	return countMappedBlocks(bitmap), nil
}

func (a *App) listDiskOverlays(diskID string, size int64) []OverlayInfo {
	dir, ok := diskOverlayDir(a.dir, diskID)
	if !ok {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []OverlayInfo
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		mac, ok := overlayFileMAC(entry.Name())
		if !ok {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		changed, err := inspectCOWOverlay(path, size)
		if err != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		changedBytes := int64(changed) * cowBlockSize
		if changedBytes > size {
			changedBytes = size
		}
		a.cowMu.Lock()
		busy := a.cowBusy[diskID]
		ref := a.cowOverlays[diskID+"/"+mac]
		inUse := ref != nil && ref.refs > 0
		a.cowMu.Unlock()
		out = append(out, OverlayInfo{
			MAC:           mac,
			ChangedBlocks: changed,
			ChangedBytes:  changedBytes,
			InUse:         inUse,
			Busy:          busy,
			Modified:      info.ModTime(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].MAC < out[j].MAC })
	return out
}

func (a *App) diskViews(disks []Disk) []DiskView {
	assigned, cards := map[string][]string{}, map[string]string{}
	a.mu.Lock()
	for mac, id := range a.st.DiskAssignments {
		if m, ok := normalizeOverlayMAC(mac); ok {
			assigned[id] = append(assigned[id], m)
		}
	}
	for mac, c := range a.st.Cards {
		if m, ok := normalizeOverlayMAC(mac); ok && c != nil {
			cards[m] = c.label()
		}
	}
	a.mu.Unlock()
	out := make([]DiskView, 0, len(disks))
	for i := range disks {
		d := disks[i]
		view := DiskView{Disk: &d, Overlays: a.listDiskOverlays(d.ID, d.Size)}
		have := map[string]bool{}
		for j := range view.Overlays {
			o := &view.Overlays[j]
			o.Card = cards[o.MAC]
			have[o.MAC] = true
		}
		sort.Strings(assigned[d.ID])
		for _, m := range assigned[d.ID] {
			if !have[m] {
				view.Assigned = append(view.Assigned, OverlayInfo{MAC: m, Card: cards[m]})
			}
		}
		out = append(out, view)
	}
	return out
}

// pruneEmptyOverlays removes left-over overlays that contain no changed
// blocks, for example after Bootbeam was stopped while a client was connected.
func (a *App) pruneEmptyOverlays() {
	a.mu.Lock()
	sizes := make(map[string]int64, len(a.st.Disks))
	for _, d := range a.st.Disks {
		if d != nil {
			sizes[d.ID] = d.Size
		}
	}
	a.mu.Unlock()
	root := filepath.Join(a.dir, "overlays")
	disks, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, de := range disks {
		if !de.IsDir() {
			continue
		}
		diskID := de.Name()
		size, ok := sizes[diskID]
		if !ok {
			continue
		}
		dir := filepath.Join(root, diskID)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			mac, ok := overlayFileMAC(entry.Name())
			if !ok {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			changed, err := inspectCOWOverlay(path, size)
			if err != nil || changed != 0 {
				continue
			}
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				log.Printf("remove untouched iSCSI overlay %s/%s: %v", diskID, mac, err)
				continue
			}
			log.Printf("Removed untouched iSCSI overlay %s/%s", diskID, mac)
		}
	}
}

// commitCOWOverlay copies the overlay's allocated blocks into the base disk
// image (fixed/dynamic VHD or VHDX) in virtual disk offsets. The operation is
// idempotent: if it is interrupted, the overlay remains in place and repeating
// the commit produces the same base image.
func commitCOWOverlay(basePath, overlayPath string, size int64) (uint64, error) {
	overlay, err := os.Open(overlayPath)
	if err != nil {
		return 0, err
	}
	defer overlay.Close()
	dataOffset, blocks, bitmap, _, err := readCOWLayout(overlay, size)
	if err != nil {
		return 0, err
	}
	changed := countMappedBlocks(bitmap)
	if changed == 0 {
		return 0, errors.New("overlay has no changes to save")
	}
	base, err := openDiskImage(basePath, true)
	if err != nil {
		return 0, err
	}
	closed := false
	defer func() {
		if !closed {
			base.Close()
		}
	}()
	if base.Size() != size {
		return 0, fmt.Errorf("base image is %d bytes, expected %d", base.Size(), size)
	}
	buf := make([]byte, cowBlockSize*64)
	mapped := func(block uint64) bool {
		return bitmap[block/8]&(1<<(block%8)) != 0
	}
	for block := uint64(0); block < blocks; {
		if !mapped(block) {
			block++
			continue
		}
		start := block
		for block < blocks && mapped(block) && block-start < 64 {
			block++
		}
		off := int64(start) * cowBlockSize
		n := int64(block-start) * cowBlockSize
		if off+n > size {
			n = size - off
		}
		if n <= 0 {
			break
		}
		if _, err := overlay.ReadAt(buf[:n], dataOffset+off); err != nil {
			return 0, fmt.Errorf("read overlay: %w", err)
		}
		if _, err := base.WriteAt(buf[:n], off); err != nil {
			return 0, fmt.Errorf("write base image: %w", err)
		}
	}
	if err := base.Sync(); err != nil {
		return 0, err
	}
	if err := base.Close(); err != nil {
		return 0, err
	}
	closed = true
	return changed, nil
}
