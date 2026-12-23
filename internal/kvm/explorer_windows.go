//go:build windows

package kvm

import (
	"net/url"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/go-ole/go-ole"
	"github.com/go-ole/go-ole/oleutil"
)

// explorerFolderForWindow returns the folder currently displayed in the File
// Explorer window identified by hwnd. ok is false when hwnd is not an Explorer
// folder window or its location cannot be resolved to a file-system path
// (for example "This PC" / "Quick access").
func explorerFolderForWindow(hwnd uintptr) (string, bool) {
	if hwnd == 0 || !isExplorerWindow(hwnd) {
		return "", false
	}
	// COM apartments are bound to OS threads.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := ole.CoInitializeEx(0, ole.COINIT_APARTMENTTHREADED); err == nil {
		defer ole.CoUninitialize()
	}

	unknown, err := oleutil.CreateObject("Shell.Application")
	if err != nil {
		return "", false
	}
	defer unknown.Release()
	shell, err := unknown.QueryInterface(ole.IID_IDispatch)
	if err != nil {
		return "", false
	}
	defer shell.Release()

	windowsV, err := oleutil.CallMethod(shell, "Windows")
	if err != nil {
		return "", false
	}
	windows := windowsV.ToIDispatch()
	if windows == nil {
		return "", false
	}
	defer windows.Release()

	countV, err := oleutil.GetProperty(windows, "Count")
	if err != nil {
		return "", false
	}
	count32, ok := countV.Value().(int32)
	if !ok || count32 <= 0 || count32 > 10000 {
		return "", false
	}
	target := uint32(hwnd)
	for i := 0; i < int(count32); i++ {
		itemV, ierr := oleutil.CallMethod(windows, "Item", i)
		if ierr != nil {
			continue
		}
		item := itemV.ToIDispatch()
		if item == nil {
			continue
		}
		itemHwnd, okHWND := dispatchHWND(item)
		if okHWND && itemHwnd == target {
			path, okPath := dispatchLocation(item)
			item.Release()
			if okPath {
				return path, true
			}
			return "", false
		}
		item.Release()
	}
	return "", false
}

func dispatchHWND(item *ole.IDispatch) (uint32, bool) {
	v, err := oleutil.GetProperty(item, "HWND")
	if err != nil {
		return 0, false
	}
	// Depending on the shell version HWND arrives as VT_I4 or VT_I8.
	switch n := v.Value().(type) {
	case int32:
		return uint32(n), true
	case int64:
		return uint32(uint64(n)), true
	}
	return 0, false
}

func dispatchLocation(item *ole.IDispatch) (string, bool) {
	v, err := oleutil.GetProperty(item, "LocationURL")
	if err != nil {
		return "", false
	}
	raw := v.ToString()
	_ = v.Clear()
	return fileURLToPath(raw)
}

// fileURLToPath converts a file:// URL (as reported by Explorer's LocationURL)
// into a local Windows path. Non-file URLs (shell:...) are rejected.
func fileURLToPath(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "file" {
		return "", false
	}
	p := u.Path
	if u.Host != "" {
		// UNC path: file://server/share/dir
		p = "//" + u.Host + p
	} else {
		// Drive path: file:///C:/dir -> /C:/dir -> C:/dir
		p = strings.TrimPrefix(p, "/")
	}
	if p == "" {
		return "", false
	}
	return filepath.Clean(filepath.FromSlash(p)), true
}
