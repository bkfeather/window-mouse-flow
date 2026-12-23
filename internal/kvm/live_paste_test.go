//go:build windows

package kvm

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

var (
	procFindWindowW      = user32.NewProc("FindWindowW")
	procPostMessageW     = user32.NewProc("PostMessageW")
	procSetForegroundWin = user32.NewProc("SetForegroundWindow")
)

// TestLiveExplorerFolderLookup opens a real File Explorer window (only when
// KVM_LIVE_EXPLORER_TEST=1) and checks that explorerFolderForWindow resolves
// its folder through Shell.Application.
func TestLiveExplorerFolderLookup(t *testing.T) {
	if os.Getenv("KVM_LIVE_EXPLORER_TEST") == "" {
		t.Skip("set KVM_LIVE_EXPLORER_TEST=1 to run")
	}
	dir, hwnd := openLiveExplorer(t)
	defer procPostMessageW.Call(hwnd, 0x0010, 0, 0) // WM_CLOSE

	var got string
	var ok bool
	for i := 0; i < 40; i++ {
		got, ok = explorerFolderForWindow(hwnd)
		if ok {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !ok {
		t.Fatalf("explorerFolderForWindow failed for hwnd %#x", hwnd)
	}
	if filepath.Clean(got) != filepath.Clean(dir) {
		t.Fatalf("folder = %q, want %q", got, dir)
	}
	t.Logf("resolved explorer folder: %s", got)
}

func openLiveExplorer(t *testing.T) (string, uintptr) {
	t.Helper()
	name := fmt.Sprintf("windowmouseflow-explorer-%d", time.Now().UnixNano())
	dir := filepath.Join(os.TempDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	cmd := exec.Command("explorer.exe", dir)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start explorer: %v", err)
	}
	_ = cmd.Wait()

	title, _ := syscall.UTF16PtrFromString(name)
	cls, _ := syscall.UTF16PtrFromString("CabinetWClass")
	var hwnd uintptr
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		h, _, _ := procFindWindowW.Call(uintptr(unsafe.Pointer(cls)), uintptr(unsafe.Pointer(title)))
		if h != 0 {
			hwnd = h
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if hwnd == 0 {
		t.Fatal("explorer window not found")
	}
	return dir, hwnd
}

// TestLivePasteDirectToExplorer is an opt-in end-to-end check with real hooks
// and a real File Explorer window: a pending remote offer + Ctrl+V (injected
// with the "forwarded from server" marker) must download the file straight
// into the folder shown by the foreground Explorer window.
func TestLivePasteDirectToExplorer(t *testing.T) {
	if os.Getenv("KVM_LIVE_EXPLORER_TEST") == "" {
		t.Skip("set KVM_LIVE_EXPLORER_TEST=1 to run")
	}
	origClip := rawClipboardSnapshot(t)
	t.Cleanup(func() { restoreClipboard(origClip) })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	scCh := make(chan *Conn, 1)
	go func() {
		nc, err := ln.Accept()
		if err != nil {
			return
		}
		c := newConn(nc)
		typ, payload, err := c.ReadFrame()
		if err != nil || typ != MsgHandshake {
			_ = c.Close()
			return
		}
		var hs Handshake
		if json.Unmarshal(payload, &hs) != nil || hs.Role != RoleClient {
			_ = c.Close()
			return
		}
		_ = c.WriteJSON(MsgHandshake, Handshake{Version: ProtocolVersion, Name: "live-fake-server", Role: RoleServer, ScreenW: 1920, ScreenH: 1080})
		scCh <- c
	}()

	rec := &eventRecorder{}
	cli := NewClient(Config{Name: "live-client", ServerAddr: ln.Addr().String()}, rec.callbacks())
	if err := cli.Connect(); err != nil {
		t.Fatalf("connect: %v\nlogs:\n%s", err, rec.logText())
	}
	t.Cleanup(cli.Disconnect)

	var sc *Conn
	select {
	case sc = <-scCh:
	case <-time.After(3 * time.Second):
		t.Fatal("fake server did not finish handshake")
	}
	t.Cleanup(func() { _ = sc.Close() })

	// Announce a remote file: the client only holds it pending.
	mustWriteJSON(t, sc, MsgFilesOffer, FilesOffer{ID: 5, Files: []FileMeta{{RelPath: "live.txt", Size: 5}}, TotalBytes: 5})
	waitFor(t, 3*time.Second, func() bool { return rec.hasTransfer("recv", "pending") }, "recv pending event")

	dir, hwnd := openLiveExplorer(t)
	defer procPostMessageW.Call(hwnd, 0x0010, 0, 0)

	// Bring Explorer to the foreground (Ctrl+V acts on the foreground window).
	// A synthetic Alt tap lifts the foreground lock so SetForegroundWindow is
	// allowed for a background process.
	foreground := false
	for i := 0; i < 30 && !foreground; i++ {
		injectKeyEx(vkMenu, 0x38, false, false, 0)
		procSetForegroundWin.Call(hwnd)
		injectKeyEx(vkMenu, 0x38, false, true, 0)
		time.Sleep(150 * time.Millisecond)
		foreground = getForegroundWindow() == hwnd
	}
	if !foreground {
		t.Skip("could not bring the Explorer window to the foreground")
	}

	// The client's hook is real here: these keys are injected with the
	// "forwarded from server" marker, exactly like keys coming from the server.
	injectKey(vkLControl, 0x1D, false, false)
	injectKey(vkV, 0x2F, false, false)
	injectKey(vkV, 0x2F, false, true)
	injectKey(vkLControl, 0x1D, false, true)

	// The client must pull the announced batch.
	_ = sc.nc.SetReadDeadline(time.Now().Add(5 * time.Second))
	var pull FilePull
	deadline := time.Now().Add(5 * time.Second)
	for {
		typ, payload, err := sc.ReadFrame()
		if err != nil {
			t.Fatalf("waiting for FilePull: %v\nlogs:\n%s", err, rec.logText())
		}
		if typ == MsgFilePull {
			if err := json.Unmarshal(payload, &pull); err != nil || pull.ID != 5 {
				t.Fatalf("pull = %s, %v", payload, err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timeout waiting for FilePull")
		}
	}
	mustWriteJSON(t, sc, MsgFileStart, FileStart{ID: 5, Index: 0, RelPath: "live.txt", Size: 5})
	if err := sc.WriteFrame(MsgFileData, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := sc.WriteFrame(MsgFileEnd, nil); err != nil {
		t.Fatal(err)
	}
	mustWriteJSON(t, sc, MsgFilesDone, FilesDone{ID: 5})
	_ = sc.nc.SetReadDeadline(time.Time{})

	// The file must land directly in the Explorer folder.
	target := filepath.Join(dir, "live.txt")
	waitFor(t, 5*time.Second, func() bool {
		data, err := os.ReadFile(target)
		return err == nil && string(data) == "hello"
	}, "live.txt written directly into the Explorer folder")
	if files := filepath.Join(RecvDir(), "5"); func() bool { _, err := os.Stat(files); return err == nil }() {
		t.Fatalf("file should not have been staged in the temp dir %s", files)
	}
	t.Logf("pasted directly into %s", dir)
}
