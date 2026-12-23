//go:build windows

package kvm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type eventRecorder struct {
	mu        sync.Mutex
	statuses  []Status
	clips     []ClipboardEvent
	transfers []TransferEvent
	logs      []string
}

func (r *eventRecorder) callbacks() Callbacks {
	return Callbacks{
		OnStatus: func(st Status) {
			r.mu.Lock()
			r.statuses = append(r.statuses, st)
			r.mu.Unlock()
		},
		OnLog: func(level, msg string) {
			r.mu.Lock()
			r.logs = append(r.logs, level+": "+msg)
			r.mu.Unlock()
		},
		OnClipboard: func(ev ClipboardEvent) {
			r.mu.Lock()
			r.clips = append(r.clips, ev)
			r.mu.Unlock()
		},
		OnTransfer: func(ev TransferEvent) {
			r.mu.Lock()
			r.transfers = append(r.transfers, ev)
			r.mu.Unlock()
		},
	}
}

func (r *eventRecorder) hasClip(dir, kind string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.clips {
		if c.Direction == dir && c.Kind == kind {
			return true
		}
	}
	return false
}

func (r *eventRecorder) hasTransfer(dir, state string) bool {
	return r.transferCount(dir, state) > 0
}

func (r *eventRecorder) transferCount(dir, state string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, ev := range r.transfers {
		if ev.Direction == dir && ev.State == state {
			n++
		}
	}
	return n
}

func (r *eventRecorder) logText() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := ""
	for _, l := range r.logs {
		out += l + "\n"
	}
	return out
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for: %s", desc)
}

func stubHooks(t *testing.T) {
	t.Helper()
	orig := startInputHooksFn
	startInputHooksFn = func(h InputHandler) (*InputHooks, error) { return nil, nil }
	t.Cleanup(func() { startInputHooksFn = orig })
}

func mustWriteJSON(t *testing.T, c *Conn, typ MsgType, v any) {
	t.Helper()
	if err := c.WriteJSON(typ, v); err != nil {
		t.Fatalf("write frame %d: %v", typ, err)
	}
}

type pulledFile struct {
	rel  string
	data []byte
}

// readPullStream consumes the streamed frames of one pulled batch.
func readPullStream(t *testing.T, c *Conn) []pulledFile {
	t.Helper()
	var files []pulledFile
	for {
		_ = c.nc.SetReadDeadline(time.Now().Add(5 * time.Second))
		typ, payload, err := c.ReadFrame()
		if err != nil {
			t.Fatalf("read frame during pull: %v", err)
		}
		switch typ {
		case MsgFileStart:
			var st FileStart
			if err := json.Unmarshal(payload, &st); err != nil {
				t.Fatal(err)
			}
			files = append(files, pulledFile{rel: st.RelPath})
		case MsgFileData:
			if len(files) == 0 {
				t.Fatal("file data without FileStart")
			}
			files[len(files)-1].data = append(files[len(files)-1].data, payload...)
		case MsgFilesDone:
			_ = c.nc.SetReadDeadline(time.Time{})
			return files
		case MsgFilesAbort:
			t.Fatalf("pull aborted: %s", payload)
		}
	}
}

// TestServerSessionClipboardAndFiles exercises the server-side session end to
// end against a raw protocol client: handshake, clipboard text both ways,
// lazy file announce + pull serving in both directions, and paste on the server.
func TestServerSessionClipboardAndFiles(t *testing.T) {
	origClip := rawClipboardSnapshot(t)
	t.Cleanup(func() { restoreClipboard(origClip) })
	stubHooks(t)

	rec := &eventRecorder{}
	srv := NewServer(Config{Name: "test-server", ListenAddr: "127.0.0.1:0"}, rec.callbacks())
	if err := srv.Start(); err != nil {
		t.Fatalf("server start: %v", err)
	}
	t.Cleanup(srv.Stop)
	addr := srv.Status().LocalAddr
	if addr == "" {
		t.Fatalf("server has no local address: %+v", srv.Status())
	}

	nc, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	conn := newConn(nc)
	defer conn.Close()

	// --- handshake ---
	mustWriteJSON(t, conn, MsgHandshake, Handshake{Version: ProtocolVersion, Name: "fake-client", Role: RoleClient, ScreenW: 1024, ScreenH: 768})
	_ = nc.SetReadDeadline(time.Now().Add(3 * time.Second))
	typ, payload, err := conn.ReadFrame()
	if err != nil || typ != MsgHandshake {
		t.Fatalf("read server handshake: typ=%d err=%v", typ, err)
	}
	var serverHello Handshake
	if err := json.Unmarshal(payload, &serverHello); err != nil {
		t.Fatalf("decode server handshake: %v", err)
	}
	if serverHello.Role != RoleServer || serverHello.Name != "test-server" || serverHello.ScreenW <= 0 || serverHello.ScreenH <= 0 {
		t.Fatalf("unexpected server handshake: %+v", serverHello)
	}
	_ = nc.SetReadDeadline(time.Time{})

	waitFor(t, 3*time.Second, func() bool {
		st := srv.Status()
		return st.State == StateConnected && st.PeerName == "fake-client"
	}, "server reports connected")

	// --- client -> server clipboard text ---
	text := "来自被控端的剪贴板 WindowMouseFlow ✓"
	mustWriteJSON(t, conn, MsgClipboardText, ClipboardText{Text: text, CopiedAt: time.Now().UnixMilli()})
	waitFor(t, 2*time.Second, func() bool { return rec.hasClip("recv", "text") }, "recv clipboard event")
	waitFor(t, 3*time.Second, func() bool { return rawClipboardSnapshot(t).Text == text }, "text applied to server clipboard")

	// --- server local copy stays local until a screen switch ---
	want := "服务端本机复制的内容"
	rawSetText(t, want)
	_ = nc.SetReadDeadline(time.Now().Add(700 * time.Millisecond))
	if typ, payload, err := conn.ReadFrame(); err == nil {
		t.Fatalf("local copy must not be sent before a screen switch, got typ=%d payload=%q", typ, payload)
	}
	_ = nc.SetReadDeadline(time.Time{})

	srv.mu.Lock()
	sess := srv.sess
	srv.mu.Unlock()
	if sess == nil || sess.paste == nil {
		t.Fatal("server session has no paste manager")
	}

	// Entering the client screen hands the server clipboard to the client.
	sess.handoffClipboardToClient()
	_ = nc.SetReadDeadline(time.Now().Add(3 * time.Second))
	typ, payload, err = conn.ReadFrame()
	if err != nil {
		t.Fatalf("server did not hand clipboard to client on switch: %v\nlogs:\n%s", err, rec.logText())
	}
	gotText, gotCopiedAt := decodeClipboardText(payload)
	if typ != MsgClipboardText || gotText != want {
		t.Fatalf("expected clipboard text frame %q, got typ=%d payload=%q", want, typ, payload)
	}
	if gotCopiedAt.IsZero() {
		t.Fatal("clipboard handoff text must carry the source copy time")
	}
	_ = nc.SetReadDeadline(time.Time{})
	waitFor(t, 2*time.Second, func() bool { return rec.hasClip("send", "text") }, "send clipboard event")

	// Switching again without a new copy must not re-send the same content.
	sess.handoffClipboardToClient()
	_ = nc.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if typ, payload, err := conn.ReadFrame(); err == nil {
		t.Fatalf("identical clipboard handoff must be skipped, got typ=%d payload=%q", typ, payload)
	}
	_ = nc.SetReadDeadline(time.Time{})

	// --- server local file copy: only metadata is announced, and only on switch ---
	src := t.TempDir()
	f1 := filepath.Join(src, "a.txt")
	data1 := bytes.Repeat([]byte("A"), 5000)
	f2 := filepath.Join(src, "b.bin")
	data2 := bytes.Repeat([]byte{1, 2, 3}, 40000)
	if err := os.WriteFile(f1, data1, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, data2, 0o644); err != nil {
		t.Fatal(err)
	}
	rawSetFiles(t, []string{f1, f2})

	_ = nc.SetReadDeadline(time.Now().Add(700 * time.Millisecond))
	if typ, payload, err := conn.ReadFrame(); err == nil {
		t.Fatalf("file copy must not be announced before a screen switch, got typ=%d payload=%q", typ, payload)
	}
	_ = nc.SetReadDeadline(time.Time{})

	sess.handoffClipboardToClient()
	_ = nc.SetReadDeadline(time.Now().Add(3 * time.Second))
	typ, payload, err = conn.ReadFrame()
	if err != nil || typ != MsgFilesOffer {
		t.Fatalf("expected files offer after switch, got typ=%d err=%v", typ, err)
	}
	var offer FilesOffer
	if err := json.Unmarshal(payload, &offer); err != nil {
		t.Fatal(err)
	}
	if len(offer.Files) != 2 || offer.TotalBytes != int64(len(data1)+len(data2)) {
		t.Fatalf("unexpected offer: %+v", offer)
	}
	// No contents before the client pulls.
	_ = nc.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if typ2, p2, err2 := conn.ReadFrame(); err2 == nil {
		t.Fatalf("unexpected frame %d after offer (%d bytes) - contents must wait for a pull", typ2, len(p2))
	}
	_ = nc.SetReadDeadline(time.Time{})
	waitFor(t, 2*time.Second, func() bool { return rec.hasTransfer("send", "pending") }, "send pending event")

	// The client pastes: it pulls and the server streams the files.
	mustWriteJSON(t, conn, MsgFilePull, FilePull{ID: offer.ID})
	got := readPullStream(t, conn)
	if len(got) != 2 || got[0].rel != "a.txt" || got[1].rel != "b.bin" {
		t.Fatalf("pulled files = %+v", got)
	}
	if !bytes.Equal(got[0].data, data1) || !bytes.Equal(got[1].data, data2) {
		t.Fatalf("pulled contents differ: %d/%d, %d/%d", len(got[0].data), len(data1), len(got[1].data), len(data2))
	}
	waitFor(t, 2*time.Second, func() bool { return rec.hasTransfer("send", "done") }, "send done event")

	// --- server local image copy: handed off to the client on switch ---
	pngData := makeTestPNG(t, 4, 3, 200, 80, 40, 255)
	rawSetImage(t, clipboardImage{Format: "png", Data: pngData})
	_ = nc.SetReadDeadline(time.Now().Add(700 * time.Millisecond))
	if typ, payload, err := conn.ReadFrame(); err == nil {
		t.Fatalf("image copy must not be sent before a screen switch, got typ=%d payload=%d bytes", typ, len(payload))
	}
	_ = nc.SetReadDeadline(time.Time{})

	sess.handoffClipboardToClient()
	_ = nc.SetReadDeadline(time.Now().Add(3 * time.Second))
	typ, payload, err = conn.ReadFrame()
	if err != nil || typ != MsgClipboardImage {
		t.Fatalf("expected clipboard image after switch, got typ=%d err=%v", typ, err)
	}
	gotImg, imgCopiedAt, derr := decodeClipboardImage(payload)
	if derr != nil {
		t.Fatalf("decode clipboard image: %v", derr)
	}
	if gotImg.Format != "png" || !bytes.Equal(gotImg.Data, pngData) {
		t.Fatalf("clipboard image mismatch: format=%q len=%d/%d", gotImg.Format, len(gotImg.Data), len(pngData))
	}
	if imgCopiedAt.IsZero() {
		t.Fatal("clipboard image handoff must carry the source copy time")
	}
	_ = nc.SetReadDeadline(time.Time{})
	waitFor(t, 2*time.Second, func() bool { return rec.hasClip("send", "image") }, "send image event")

	// 相同图片再次切屏应被内容指纹去重跳过。
	sess.handoffClipboardToClient()
	_ = nc.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if typ, payload, err := conn.ReadFrame(); err == nil {
		t.Fatalf("identical image handoff must be skipped, got typ=%d payload=%d bytes", typ, len(payload))
	}
	_ = nc.SetReadDeadline(time.Time{})

	// --- client copies files: server only holds them pending until paste ---
	mustWriteJSON(t, conn, MsgFilesOffer, FilesOffer{ID: 9, Files: []FileMeta{{RelPath: "c.txt", Size: 5}}, TotalBytes: 5})
	waitFor(t, 2*time.Second, func() bool { return rec.hasClip("recv", "files") }, "recv clipboard files event")
	waitFor(t, 2*time.Second, func() bool { return rec.hasTransfer("recv", "pending") }, "recv pending event")
	if snap := rawClipboardSnapshot(t); len(snap.Files) != 0 || snap.Text != "" {
		t.Fatalf("server clipboard should be cleared while the offer is pending: %+v", snap)
	}
	if _, err := os.Stat(filepath.Join(RecvDir(), "9")); err == nil {
		t.Fatal("files were downloaded before any paste happened")
	}

	// Simulate Ctrl+V in an Explorer window showing destDir.
	destDir := t.TempDir()
	origExplorer := explorerFolderFn
	explorerFolderFn = func(hwnd uintptr) (string, bool) { return destDir, true }
	t.Cleanup(func() { explorerFolderFn = origExplorer })

	pasteDone := make(chan struct{})
	go func() {
		sess.paste.handlePaste(0x1234)
		close(pasteDone)
	}()

	_ = nc.SetReadDeadline(time.Now().Add(3 * time.Second))
	typ, payload, err = conn.ReadFrame()
	if err != nil || typ != MsgFilePull {
		t.Fatalf("expected pull request from pasting server, got typ=%d err=%v", typ, err)
	}
	var pull FilePull
	if err := json.Unmarshal(payload, &pull); err != nil || pull.ID != 9 {
		t.Fatalf("pull request = %s, %v", payload, err)
	}
	mustWriteJSON(t, conn, MsgFileStart, FileStart{ID: 9, Index: 0, RelPath: "c.txt", Size: 5})
	if err := conn.WriteFrame(MsgFileData, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteFrame(MsgFileEnd, nil); err != nil {
		t.Fatal(err)
	}
	mustWriteJSON(t, conn, MsgFilesDone, FilesDone{ID: 9})
	_ = nc.SetReadDeadline(time.Time{})

	select {
	case <-pasteDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("paste did not finish\nlogs:\n%s", rec.logText())
	}
	if data, err := os.ReadFile(filepath.Join(destDir, "c.txt")); err != nil || string(data) != "hello" {
		t.Fatalf("pasted file = %q, %v", data, err)
	}
	waitFor(t, 2*time.Second, func() bool { return rec.hasTransfer("recv", "done") }, "recv done event")
	// The offer stays pending (and the clipboard stays cleared) so the user
	// can paste the same files again somewhere else.
	if snap := rawClipboardSnapshot(t); len(snap.Files) != 0 || snap.Text != "" {
		t.Fatalf("clipboard should still be cleared while pending: %+v", snap)
	}

	// --- leaving the client screen asks the client for its clipboard ---
	sess.requestClientClipboard()
	_ = nc.SetReadDeadline(time.Now().Add(3 * time.Second))
	typ, payload, err = conn.ReadFrame()
	if err != nil || typ != MsgClipboardRequest || len(payload) != 0 {
		t.Fatalf("expected clipboard request when returning to the server, got typ=%d payload=%q err=%v", typ, payload, err)
	}
	_ = nc.SetReadDeadline(time.Time{})

	// --- disconnect -> back to listening ---
	_ = conn.Close()
	waitFor(t, 3*time.Second, func() bool { return srv.Status().State == StateListening }, "server back to listening")
}

// TestClientSessionInputClipboardAndFiles exercises the client end to end
// against a raw protocol server: handshake, input injection calls, clipboard
// text, lazy file offers with Explorer paste and generic-app paste fallback,
// and local file copy announcement.
func TestClientSessionInputClipboardAndFiles(t *testing.T) {
	origClip := rawClipboardSnapshot(t)
	t.Cleanup(func() { restoreClipboard(origClip) })
	stubHooks(t)

	var mu sync.Mutex
	var injected []string
	record := func(s string) {
		mu.Lock()
		injected = append(injected, s)
		mu.Unlock()
	}
	origAbs, origBtn, origWheel, origKey := injectMouseAbsFn, injectMouseButtonFn, injectMouseWheelFn, injectKeyFn
	injectMouseAbsFn = func(nx, ny uint16) { record(fmt.Sprintf("abs:%d,%d", nx, ny)) }
	injectMouseButtonFn = func(b uint8, down bool) { record(fmt.Sprintf("btn:%d:%v", b, down)) }
	injectMouseWheelFn = func(dx, dy int32) { record(fmt.Sprintf("wheel:%d:%d", dx, dy)) }
	injectKeyFn = func(vk, scan uint16, ext, up bool) { record(fmt.Sprintf("key:%d:%d:%v:%v", vk, scan, ext, up)) }
	t.Cleanup(func() {
		injectMouseAbsFn, injectMouseButtonFn, injectMouseWheelFn, injectKeyFn = origAbs, origBtn, origWheel, origKey
	})

	var syntheticCount int32
	origExplorer := explorerFolderFn
	origSynthetic := injectSyntheticPasteFn
	origForeground := foregroundWindowFn
	injectSyntheticPasteFn = func() { atomic.AddInt32(&syntheticCount, 1) }
	t.Cleanup(func() {
		explorerFolderFn = origExplorer
		injectSyntheticPasteFn = origSynthetic
		foregroundWindowFn = origForeground
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	srvConnCh := make(chan *Conn, 1)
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
		if err := json.Unmarshal(payload, &hs); err != nil || hs.Role != RoleClient || hs.ScreenW <= 0 || hs.ScreenH <= 0 {
			_ = c.Close()
			return
		}
		_ = c.WriteJSON(MsgHandshake, Handshake{Version: ProtocolVersion, Name: "fake-server", Role: RoleServer, ScreenW: 1920, ScreenH: 1080})
		srvConnCh <- c
	}()

	rec := &eventRecorder{}
	cli := NewClient(Config{Name: "test-client", ServerAddr: ln.Addr().String()}, rec.callbacks())
	if err := cli.Connect(); err != nil {
		t.Fatalf("connect: %v\nlogs:\n%s", err, rec.logText())
	}
	t.Cleanup(cli.Disconnect)

	st := cli.Status()
	if st.State != StateConnected || st.PeerName != "fake-server" {
		t.Fatalf("unexpected client status: %+v", st)
	}
	doneCh := cli.Done()
	if doneCh == nil {
		t.Fatal("Done() should return the session channel while connected")
	}

	var sc *Conn
	select {
	case sc = <-srvConnCh:
	case <-time.After(3 * time.Second):
		t.Fatal("fake server did not finish handshake")
	}
	t.Cleanup(func() { _ = sc.Close() })

	// --- input forwarding / injection ---
	frames := []struct {
		typ     MsgType
		payload []byte
	}{
		{MsgMouseAbs, encodeMouseAbs(12345, 54321)},
		{MsgMouseButton, encodeMouseButton(1, true)},
		{MsgMouseButton, encodeMouseButton(1, false)},
		{MsgMouseWheel, encodeMouseWheel(0, -120)},
		{MsgKey, encodeKey(0x41, 0x1E, false, false)},
		{MsgKey, encodeKey(0x41, 0x1E, false, true)},
	}
	for _, f := range frames {
		if err := sc.WriteFrame(f.typ, f.payload); err != nil {
			t.Fatalf("send input frame: %v", err)
		}
	}
	wantInjected := []string{"abs:12345,54321", "btn:1:true", "btn:1:false", "wheel:0:-120", "key:65:30:false:false", "key:65:30:false:true"}
	waitFor(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(injected) == len(wantInjected)
	}, "all input events injected")
	mu.Lock()
	for i := range wantInjected {
		if injected[i] != wantInjected[i] {
			t.Fatalf("injection[%d] = %q, want %q (%v)", i, injected[i], wantInjected[i], injected)
		}
	}
	mu.Unlock()

	// --- server -> client clipboard text ---
	text := "服务端发来的剪贴板文本"
	mustWriteJSON(t, sc, MsgClipboardText, ClipboardText{Text: text, CopiedAt: time.Now().UnixMilli()})
	waitFor(t, 2*time.Second, func() bool { return rec.hasClip("recv", "text") }, "recv clipboard event")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && rawClipboardSnapshot(t).Text != text {
		time.Sleep(25 * time.Millisecond)
	}
	if snap := rawClipboardSnapshot(t); snap.Text != text {
		t.Fatalf("text not applied to client clipboard: clipboard=%+v logs=%s", snap, rec.logText())
	}

	cli.mu.Lock()
	cs := cli.sess
	cli.mu.Unlock()
	if cs == nil || cs.paste == nil {
		t.Fatal("client session has no paste manager")
	}

	// --- server file copy: pending only, files land in the Explorer folder on paste ---
	mustWriteJSON(t, sc, MsgFilesOffer, FilesOffer{ID: 3, Files: []FileMeta{
		{RelPath: "folder/a.txt", Size: 11},
		{RelPath: "root.txt", Size: 4},
	}, TotalBytes: 15})
	waitFor(t, 2*time.Second, func() bool { return rec.hasClip("recv", "files") }, "recv clipboard files event")
	waitFor(t, 2*time.Second, func() bool { return rec.hasTransfer("recv", "pending") }, "recv pending event")
	if snap := rawClipboardSnapshot(t); len(snap.Files) != 0 || snap.Text != "" {
		t.Fatalf("client clipboard should be cleared while the offer is pending: %+v", snap)
	}
	if _, err := os.Stat(filepath.Join(RecvDir(), "3")); err == nil {
		t.Fatal("files were downloaded before any paste")
	}

	destDir := t.TempDir()
	explorerFolderFn = func(hwnd uintptr) (string, bool) { return destDir, true }
	pasteDone := make(chan struct{})
	go func() {
		cs.paste.handlePaste(0x77)
		close(pasteDone)
	}()
	_ = sc.nc.SetReadDeadline(time.Now().Add(3 * time.Second))
	typ, payload, err := sc.ReadFrame()
	if err != nil || typ != MsgFilePull {
		t.Fatalf("expected pull frame from client paste, got typ=%d err=%v", typ, err)
	}
	var pull FilePull
	if err := json.Unmarshal(payload, &pull); err != nil || pull.ID != 3 {
		t.Fatalf("pull = %s, %v", payload, err)
	}
	mustWriteJSON(t, sc, MsgFileStart, FileStart{ID: 3, Index: 0, RelPath: "folder/a.txt", Size: 11})
	if err := sc.WriteFrame(MsgFileData, []byte("hello world")); err != nil {
		t.Fatal(err)
	}
	if err := sc.WriteFrame(MsgFileEnd, nil); err != nil {
		t.Fatal(err)
	}
	mustWriteJSON(t, sc, MsgFileStart, FileStart{ID: 3, Index: 1, RelPath: "root.txt", Size: 4})
	if err := sc.WriteFrame(MsgFileData, []byte("root")); err != nil {
		t.Fatal(err)
	}
	if err := sc.WriteFrame(MsgFileEnd, nil); err != nil {
		t.Fatal(err)
	}
	mustWriteJSON(t, sc, MsgFilesDone, FilesDone{ID: 3})
	_ = sc.nc.SetReadDeadline(time.Time{})

	select {
	case <-pasteDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("paste did not finish\nlogs:\n%s", rec.logText())
	}
	if data, err := os.ReadFile(filepath.Join(destDir, "folder", "a.txt")); err != nil || string(data) != "hello world" {
		t.Fatalf("pasted folder/a.txt = %q, %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(destDir, "root.txt")); err != nil || string(data) != "root" {
		t.Fatalf("pasted root.txt = %q, %v", data, err)
	}
	waitFor(t, 2*time.Second, func() bool { return rec.hasTransfer("recv", "done") }, "recv done event")

	// --- paste in a generic app: temp download + clipboard + synthetic Ctrl+V ---
	mustWriteJSON(t, sc, MsgFilesOffer, FilesOffer{ID: 4, Files: []FileMeta{{RelPath: "x.txt", Size: 3}}, TotalBytes: 3})
	waitFor(t, 2*time.Second, func() bool { return rec.transferCount("recv", "pending") >= 2 }, "second pending event")
	explorerFolderFn = func(hwnd uintptr) (string, bool) { return "", false }
	foregroundWindowFn = func() uintptr { return 0x88 }
	pasteDone2 := make(chan struct{})
	go func() {
		cs.paste.handlePaste(0x88)
		close(pasteDone2)
	}()
	_ = sc.nc.SetReadDeadline(time.Now().Add(3 * time.Second))
	typ, payload, err = sc.ReadFrame()
	if err != nil || typ != MsgFilePull {
		t.Fatalf("expected pull frame for fallback paste, got typ=%d err=%v", typ, err)
	}
	if err := json.Unmarshal(payload, &pull); err != nil || pull.ID != 4 {
		t.Fatalf("pull = %s, %v", payload, err)
	}
	mustWriteJSON(t, sc, MsgFileStart, FileStart{ID: 4, RelPath: "x.txt", Size: 3})
	if err := sc.WriteFrame(MsgFileData, []byte("abc")); err != nil {
		t.Fatal(err)
	}
	if err := sc.WriteFrame(MsgFileEnd, nil); err != nil {
		t.Fatal(err)
	}
	mustWriteJSON(t, sc, MsgFilesDone, FilesDone{ID: 4})
	_ = sc.nc.SetReadDeadline(time.Time{})

	select {
	case <-pasteDone2:
	case <-time.After(5 * time.Second):
		t.Fatalf("fallback paste did not finish\nlogs:\n%s", rec.logText())
	}
	batch := filepath.Join(RecvDir(), "4")
	if data, err := os.ReadFile(filepath.Join(batch, "x.txt")); err != nil || string(data) != "abc" {
		t.Fatalf("temp downloaded x.txt = %q, %v", data, err)
	}
	// The synthetic Ctrl+V is only sent after the clipboard has been populated.
	waitFor(t, 2*time.Second, func() bool { return atomic.LoadInt32(&syntheticCount) == 1 }, "synthetic Ctrl+V injected")
	waitFor(t, 2*time.Second, func() bool { return rec.hasTransfer("recv", "done") }, "recv done event (fallback)")
	if files := rawClipboardSnapshot(t).Files; len(files) != 1 || files[0] != filepath.Join(batch, "x.txt") {
		t.Fatalf("fallback clipboard files = %v, want [%s]", files, filepath.Join(batch, "x.txt"))
	}

	// --- pending remote offer: a clipboard request must not answer it ---
	mustWriteJSON(t, sc, MsgFilesOffer, FilesOffer{ID: 6, Files: []FileMeta{{RelPath: "remote.txt", Size: 1}}, TotalBytes: 1})
	waitFor(t, 2*time.Second, func() bool { return rec.transferCount("recv", "pending") >= 3 }, "third pending event")
	if err := sc.WriteFrame(MsgClipboardRequest, nil); err != nil {
		t.Fatal(err)
	}
	_ = sc.nc.SetReadDeadline(time.Now().Add(350 * time.Millisecond))
	if typ, payload, err := sc.ReadFrame(); err == nil {
		t.Fatalf("pending remote offer must not answer clipboard request, got typ=%d payload=%q", typ, payload)
	}
	_ = sc.nc.SetReadDeadline(time.Time{})

	// --- server -> client clipboard image ---
	serverPNG := makeTestPNG(t, 3, 2, 15, 120, 220, 255)
	imgPayload, err := encodeClipboardImage(clipboardImage{Format: "png", Data: serverPNG}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := sc.WriteFrame(MsgClipboardImage, imgPayload); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool { return rec.hasClip("recv", "image") }, "recv clipboard image event")
	if snap := rawClipboardSnapshot(t); snap.Image == nil || snap.Image.Format != "png" || !bytes.Equal(snap.Image.Data, serverPNG) {
		t.Fatalf("client clipboard image = %+v", snap.Image)
	}

	// --- client local text copy stays local until the server returns ---
	localText := "被控端本机复制的文字"
	rawSetText(t, localText)
	_ = sc.nc.SetReadDeadline(time.Now().Add(700 * time.Millisecond))
	if typ, payload, err := sc.ReadFrame(); err == nil {
		t.Fatalf("local copy must not be sent before a screen switch, got typ=%d payload=%q", typ, payload)
	}
	_ = sc.nc.SetReadDeadline(time.Time{})
	if err := sc.WriteFrame(MsgClipboardRequest, nil); err != nil {
		t.Fatal(err)
	}
	_ = sc.nc.SetReadDeadline(time.Now().Add(3 * time.Second))
	typ, payload, err = sc.ReadFrame()
	if err != nil || typ != MsgClipboardText {
		t.Fatalf("expected client clipboard text after request, got typ=%d err=%v", typ, err)
	}
	gotText, gotCopiedAt := decodeClipboardText(payload)
	if gotText != localText {
		t.Fatalf("handoff text = %q, want %q", gotText, localText)
	}
	if gotCopiedAt.IsZero() {
		t.Fatal("client handoff text must carry the source copy time")
	}
	_ = sc.nc.SetReadDeadline(time.Time{})
	waitFor(t, 2*time.Second, func() bool { return rec.hasClip("send", "text") }, "send clipboard text event")

	// A second request with unchanged clipboard content is skipped.
	if err := sc.WriteFrame(MsgClipboardRequest, nil); err != nil {
		t.Fatal(err)
	}
	_ = sc.nc.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if typ, payload, err := sc.ReadFrame(); err == nil {
		t.Fatalf("identical clipboard handoff must be skipped, got typ=%d payload=%q", typ, payload)
	}
	_ = sc.nc.SetReadDeadline(time.Time{})

	// --- client local image copy: sent to the server on request ---
	clientPNG := makeTestPNG(t, 2, 3, 240, 200, 10, 255)
	rawSetImage(t, clipboardImage{Format: "png", Data: clientPNG})
	_ = sc.nc.SetReadDeadline(time.Now().Add(700 * time.Millisecond))
	if typ, payload, err := sc.ReadFrame(); err == nil {
		t.Fatalf("image copy must not be sent before a screen switch, got typ=%d payload=%d bytes", typ, len(payload))
	}
	_ = sc.nc.SetReadDeadline(time.Time{})
	if err := sc.WriteFrame(MsgClipboardRequest, nil); err != nil {
		t.Fatal(err)
	}
	_ = sc.nc.SetReadDeadline(time.Now().Add(3 * time.Second))
	typ, payload, err = sc.ReadFrame()
	if err != nil || typ != MsgClipboardImage {
		t.Fatalf("expected client clipboard image after request, got typ=%d err=%v", typ, err)
	}
	gotImg, imgCopiedAt, derr := decodeClipboardImage(payload)
	if derr != nil || gotImg.Format != "png" || !bytes.Equal(gotImg.Data, clientPNG) || imgCopiedAt.IsZero() {
		t.Fatalf("client image handoff = format %q len %d copiedAt %v err %v", gotImg.Format, len(gotImg.Data), imgCopiedAt, derr)
	}
	_ = sc.nc.SetReadDeadline(time.Time{})
	waitFor(t, 2*time.Second, func() bool { return rec.hasClip("send", "image") }, "send image event")

	// --- client local file copy: announced only when the server requests it ---
	fLocal := filepath.Join(t.TempDir(), "local.txt")
	localData := []byte("local-data")
	if err := os.WriteFile(fLocal, localData, 0o644); err != nil {
		t.Fatal(err)
	}
	rawSetFiles(t, []string{fLocal})
	_ = sc.nc.SetReadDeadline(time.Now().Add(700 * time.Millisecond))
	if typ, payload, err := sc.ReadFrame(); err == nil {
		t.Fatalf("file copy must not be announced before a screen switch, got typ=%d payload=%q", typ, payload)
	}
	_ = sc.nc.SetReadDeadline(time.Time{})

	if err := sc.WriteFrame(MsgClipboardRequest, nil); err != nil {
		t.Fatal(err)
	}
	_ = sc.nc.SetReadDeadline(time.Now().Add(3 * time.Second))
	typ, payload, err = sc.ReadFrame()
	if err != nil || typ != MsgFilesOffer {
		t.Fatalf("expected offer from client after clipboard request, got typ=%d err=%v", typ, err)
	}
	var offer FilesOffer
	if err := json.Unmarshal(payload, &offer); err != nil {
		t.Fatal(err)
	}
	if len(offer.Files) != 1 || offer.Files[0].RelPath != "local.txt" || offer.Files[0].Size != int64(len(localData)) {
		t.Fatalf("offer = %+v", offer)
	}
	// Nothing streamed before the server pulls.
	_ = sc.nc.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if typ2, p2, err2 := sc.ReadFrame(); err2 == nil {
		t.Fatalf("unexpected frame %d after offer (%d bytes)", typ2, len(p2))
	}
	_ = sc.nc.SetReadDeadline(time.Time{})
	waitFor(t, 2*time.Second, func() bool { return rec.hasTransfer("send", "pending") }, "send pending event")

	mustWriteJSON(t, sc, MsgFilePull, FilePull{ID: offer.ID})
	got := readPullStream(t, sc)
	if len(got) != 1 || got[0].rel != "local.txt" || !bytes.Equal(got[0].data, localData) {
		t.Fatalf("pulled client files = %+v", got)
	}
	waitFor(t, 2*time.Second, func() bool { return rec.hasTransfer("send", "done") }, "send done event")

	// --- disconnect ---
	cli.Disconnect()
	select {
	case <-doneCh:
	default:
		t.Fatal("Done() channel should be closed once the session ended")
	}
	if st := cli.Status(); st.State != StateStopped {
		t.Fatalf("client state after disconnect = %q", st.State)
	}
	if cli.Done() != nil {
		t.Fatal("Done() should be nil after disconnect")
	}
}
