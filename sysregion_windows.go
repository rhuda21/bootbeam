package main

import (
	"strings"
	"syscall"
	"unsafe"
)

func regString(root syscall.Handle, path, name string) string {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return ""
	}
	var key syscall.Handle
	if syscall.RegOpenKeyEx(root, p, 0, syscall.KEY_READ, &key) != nil {
		return ""
	}
	defer syscall.RegCloseKey(key)
	n, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return ""
	}
	var typ uint32
	buf := make([]uint16, 256)
	size := uint32(len(buf) * 2)
	if syscall.RegQueryValueEx(key, n, nil, &typ, (*byte)(unsafe.Pointer(&buf[0])), &size) != nil || typ != syscall.REG_SZ {
		return ""
	}
	return strings.TrimSpace(syscall.UTF16ToString(buf[:size/2]))
}

// currentRegion reads the region, first keyboard layout and time zone of the
// Windows user running Bootbeam.
func currentRegion() systemRegion {
	first := regString(syscall.HKEY_CURRENT_USER, `Keyboard Layout\Preload`, "1")
	return systemRegion{
		Locale:   regString(syscall.HKEY_CURRENT_USER, `Control Panel\International`, "LocaleName"),
		Keyboard: inputLocale(first, regString(syscall.HKEY_CURRENT_USER, `Keyboard Layout\Substitutes`, first)),
		TimeZone: regString(syscall.HKEY_LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\TimeZoneInformation`, "TimeZoneKeyName"),
	}
}
