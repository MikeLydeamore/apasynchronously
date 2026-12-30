package main

import (
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

// findSteam returns the location of steam.exe, or "" if Steam isn't installed.
func findSteam() string {
	for _, exe := range []string{registryString(`Software\Valve\Steam`, "SteamExe"),
		filepath.Join(os.Getenv("ProgramFiles(x86)"), "Steam", "steam.exe")} {
		if st, err := os.Stat(exe); err == nil && !st.IsDir() {
			return filepath.FromSlash(exe)
		}
	}
	return ""
}

// registryString reads a value under HKEY_CURRENT_USER.
func registryString(key, name string) string {
	k, err := syscall.UTF16PtrFromString(key)
	if err != nil {
		return ""
	}
	n, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return ""
	}
	var h syscall.Handle
	if syscall.RegOpenKeyEx(syscall.HKEY_CURRENT_USER, k, 0, syscall.KEY_READ, &h) != nil {
		return ""
	}
	defer syscall.RegCloseKey(h)
	var buf [1024]uint16
	var kind uint32
	size := uint32(len(buf) * 2)
	if syscall.RegQueryValueEx(h, n, nil, &kind, (*byte)(unsafe.Pointer(&buf[0])), &size) != nil || kind != syscall.REG_SZ {
		return ""
	}
	return syscall.UTF16ToString(buf[:size/2])
}

// openShared opens a file so that another program can still rename it meanwhile. Factorio renames
// its log each time it starts, and fails if it can't.
func openShared(path string) (*os.File, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}
