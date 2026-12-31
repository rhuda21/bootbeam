package main

import (
	"errors"
	"os"
	"path/filepath"
)

// diskIsBlank reports whether a virtual disk, as one computer sees it, has no
// partition table or boot sector, so nothing can start from it. A disk that
// cannot be checked counts as not blank and is started as usual.
func (a *App) diskIsBlank(disk *Disk, mac string) bool {
	b, err := a.diskHead(disk, mac)
	if err != nil {
		return false
	}
	return !(b[510] == 0x55 && b[511] == 0xaa) && string(b[512:520]) != "EFI PART"
}

// diskHead reads the first two sectors through the computer's overlay. It only
// reads: opening the overlay the normal way would create it.
func (a *App) diskHead(disk *Disk, mac string) ([]byte, error) {
	b := make([]byte, 2*iscsiDiskBlockSize)
	dir, ok := diskOverlayDir(a.dir, disk.ID)
	hex, macOK := normalizeOverlayMAC(mac)
	if !ok || !macOK {
		return nil, errors.New("no overlay for this disk and computer")
	}
	f, err := os.Open(filepath.Join(dir, hex+".cow"))
	if err == nil {
		defer f.Close()
		dataOffset, _, bitmap, _, err := readCOWLayout(f, disk.Size)
		if err != nil {
			return nil, err
		}
		if bitmap[0]&1 != 0 { // the first block is in the overlay
			_, err = f.ReadAt(b, dataOffset)
			return b, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	img, err := openDiskImage(disk.Path, false)
	if err != nil {
		return nil, err
	}
	defer img.Close()
	_, err = img.ReadAt(b, 0)
	return b, err
}
