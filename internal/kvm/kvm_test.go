//go:build windows

package kvm

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/png"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestProtocolCodecs(t *testing.T) {
	nx, ny, err := decodeMouseAbs(encodeMouseAbs(1234, 65535))
	if err != nil || nx != 1234 || ny != 65535 {
		t.Fatalf("mouse abs roundtrip: %d %d %v", nx, ny, err)
	}
	b, down, err := decodeMouseButton(encodeMouseButton(4, true))
	if err != nil || b != 4 || !down {
		t.Fatalf("mouse button roundtrip: %d %v %v", b, down, err)
	}
	dx, dy, err := decodeMouseWheel(encodeMouseWheel(-120, 240))
	if err != nil || dx != -120 || dy != 240 {
		t.Fatalf("wheel roundtrip: %d %d %v", dx, dy, err)
	}
	vk, scan, ext, up, err := decodeKey(encodeKey(0x25, 0x4B, true, true))
	if err != nil || vk != 0x25 || scan != 0x4B || !ext || !up {
		t.Fatalf("key roundtrip: %x %x %v %v %v", vk, scan, ext, up, err)
	}
	if _, _, _, _, err := decodeKey([]byte{1, 2}); err == nil {
		t.Fatal("expected error for short key payload")
	}
}

func TestConnFraming(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	ca, cb := newConn(a), newConn(b)

	done := make(chan error, 1)
	go func() {
		if err := ca.WriteFrame(MsgPing, nil); err != nil {
			done <- err
			return
		}
		if err := ca.WriteJSON(MsgHandshake, Handshake{Version: 1, Name: "测试", Role: RoleClient, ScreenW: 1920, ScreenH: 1080}); err != nil {
			done <- err
			return
		}
		if err := ca.WriteFrame(MsgFileData, []byte("payload")); err != nil {
			done <- err
			return
		}
		done <- nil
	}()

	if typ, p, err := cb.ReadFrame(); err != nil || typ != MsgPing || len(p) != 0 {
		t.Fatalf("frame 1: %v %d %v", typ, len(p), err)
	}
	typ, p, err := cb.ReadFrame()
	if err != nil || typ != MsgHandshake {
		t.Fatalf("frame 2: %v %v", typ, err)
	}
	var hs Handshake
	if err := json.Unmarshal(p, &hs); err != nil || hs.Name != "测试" || hs.ScreenW != 1920 {
		t.Fatalf("handshake: %+v %v", hs, err)
	}
	if typ, p, err := cb.ReadFrame(); err != nil || typ != MsgFileData || string(p) != "payload" {
		t.Fatalf("frame 3: %v %q %v", typ, p, err)
	}
	if err := <-done; err != nil {
		t.Fatalf("writer: %v", err)
	}
}

func TestSanitizeRelPath(t *testing.T) {
	good := map[string]string{
		"a.txt":      "a.txt",
		"dir/b.txt":  "dir/b.txt",
		`dir\b.txt`:  "dir/b.txt",
		"a//b/c.txt": "a/b/c.txt",
		"中文/文件.txt":  "中文/文件.txt",
	}
	for in, want := range good {
		got, ok := sanitizeRelPath(in)
		if !ok || got != want {
			t.Errorf("sanitizeRelPath(%q) = %q,%v want %q", in, got, ok, want)
		}
	}
	bad := []string{"", ".", "..", "../x", `..\x`, "/abs", `C:\x`, "c:x", "a/../../b", "a/./../b"}
	for _, in := range bad {
		if got, ok := sanitizeRelPath(in); ok {
			t.Errorf("sanitizeRelPath(%q) = %q, want rejection", in, got)
		}
	}
}

func TestFileURLToPath(t *testing.T) {
	cases := map[string]string{
		"file:///C:/Users/PC/Desktop/":                    `C:\Users\PC\Desktop`,
		"file:///C:/Users/PC/%E6%96%87%E4%BB%B6%E5%A4%B9": `C:\Users\PC\文件夹`,
		"file://server/share/dir/":                        `\\server\share\dir`,
	}
	for in, want := range cases {
		got, ok := fileURLToPath(in)
		if !ok || got != want {
			t.Errorf("fileURLToPath(%q) = %q,%v want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "shell:MyComputerFolder", "http://x/y", "file:///"} {
		if got, ok := fileURLToPath(bad); ok {
			t.Errorf("fileURLToPath(%q) = %q, want rejection", bad, got)
		}
	}
}

func TestUniqueTopName(t *testing.T) {
	dir := t.TempDir()
	if got := uniqueTopName(dir, "报告.docx", false); got != "报告.docx" {
		t.Fatalf("free name = %q", got)
	}
	for _, n := range []string{"报告.docx", "报告 (2).docx", "报告 (3).docx"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := uniqueTopName(dir, "报告.docx", false); got != "报告 (4).docx" {
		t.Fatalf("next free file name = %q", got)
	}
	if err := os.Mkdir(filepath.Join(dir, "folder"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := uniqueTopName(dir, "folder", true); got != "folder (2)" {
		t.Fatalf("next free dir name = %q", got)
	}
	if got := uniqueTopName(dir, ".gitignore", false); got != ".gitignore" {
		t.Fatalf("dotfile name = %q", got)
	}
}

// TestFileHubAnnounceAndPull verifies the lazy file protocol: copying only
// announces metadata, and contents are streamed only after MsgFilePull.
func TestFileHubAnnounceAndPull(t *testing.T) {
	src := t.TempDir()
	single := filepath.Join(src, "single.txt")
	singleData := bytes.Repeat([]byte("single-"), 1000)
	if err := os.WriteFile(single, singleData, 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(src, "folder")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	big := bytes.Repeat([]byte{1, 2, 3, 4, 5, 6, 7}, 30000) // > 3 chunks
	if err := os.WriteFile(filepath.Join(dir, "big.bin"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "空.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	hubConn, recvConn := newConn(a), newConn(b)

	var mu sync.Mutex
	var events []TransferEvent
	cb := Callbacks{OnTransfer: func(ev TransferEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}}
	hasEvent := func(dir, state string) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, ev := range events {
			if ev.Direction == dir && ev.State == state {
				return true
			}
		}
		return false
	}
	hub := newFileHub(hubConn, cb)
	tempBase := t.TempDir()
	recv := newFileReceiver(tempBase, cb)
	// Minimal hub-side loop: serve every pull request that arrives.
	go func() {
		for {
			typ, payload, err := hubConn.ReadFrame()
			if err != nil {
				return
			}
			if typ != MsgFilePull {
				continue
			}
			var pull FilePull
			if json.Unmarshal(payload, &pull) == nil {
				go hub.Serve(pull.ID)
			}
		}
	}()

	// --- announce: metadata only ---
	go hub.Announce([]string{single, dir}, time.Now())
	typ, payload, err := recvConn.ReadFrame()
	if err != nil || typ != MsgFilesOffer {
		t.Fatalf("expected offer frame, got typ=%d err=%v", typ, err)
	}
	var offer FilesOffer
	if err := json.Unmarshal(payload, &offer); err != nil {
		t.Fatal(err)
	}
	if len(offer.Files) != 3 {
		t.Fatalf("offer files = %+v", offer.Files)
	}
	wantTotal := int64(len(singleData) + len(big) + 5)
	if offer.TotalBytes != wantTotal {
		t.Fatalf("offer total = %d, want %d", offer.TotalBytes, wantTotal)
	}
	rels := map[string]int64{}
	for _, f := range offer.Files {
		rels[f.RelPath] = f.Size
	}
	if rels["single.txt"] != int64(len(singleData)) || rels["folder/big.bin"] != int64(len(big)) || rels["folder/sub/空.txt"] != 5 {
		t.Fatalf("offer rel paths = %v", rels)
	}
	// Nothing else may arrive until the peer pulls.
	_ = b.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if typ2, p2, err2 := recvConn.ReadFrame(); err2 == nil {
		t.Fatalf("unexpected frame %d right after the offer (%d bytes)", typ2, len(p2))
	}
	_ = b.SetReadDeadline(time.Time{})
	waitFor(t, 2*time.Second, func() bool { return hasEvent("send", "pending") }, "send pending event")

	// --- pull from a folder (File Explorer paste): files land in destDir ---
	dest := t.TempDir()
	if err := os.WriteFile(filepath.Join(dest, "single.txt"), []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	resCh := recv.BeginPull(offer, dest)
	if err := recvConn.WriteJSON(MsgFilePull, FilePull{ID: offer.ID}); err != nil {
		t.Fatal(err)
	}
	for {
		typ, payload, err := recvConn.ReadFrame()
		if err != nil {
			t.Fatalf("read frame during pull: %v", err)
		}
		recv.Handle(typ, payload)
		if typ == MsgFilesDone || typ == MsgFilesAbort {
			break
		}
	}
	res := <-resCh
	if res.err != "" {
		t.Fatalf("pull failed: %s", res.err)
	}
	wantPaths := []string{filepath.Join(dest, "single (2).txt"), filepath.Join(dest, "folder")}
	if len(res.paths) != 2 || res.paths[0] != wantPaths[0] || res.paths[1] != wantPaths[1] {
		t.Fatalf("result paths = %v, want %v", res.paths, wantPaths)
	}
	checkFile := func(path string, want []byte) {
		t.Helper()
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%s differs (len %d vs %d)", path, len(got), len(want))
		}
	}
	checkFile(filepath.Join(dest, "single.txt"), []byte("keep me"))
	checkFile(filepath.Join(dest, "single (2).txt"), singleData)
	checkFile(filepath.Join(dest, "folder", "big.bin"), big)
	checkFile(filepath.Join(dest, "folder", "sub", "空.txt"), []byte("hello"))
	waitFor(t, 2*time.Second, func() bool { return hasEvent("send", "done") && hasEvent("recv", "done") }, "done events")

	// --- pull again into the temp directory (generic app paste fallback) ---
	resCh2 := recv.BeginPull(offer, "")
	if err := recvConn.WriteJSON(MsgFilePull, FilePull{ID: offer.ID}); err != nil {
		t.Fatal(err)
	}
	for {
		typ, payload, err := recvConn.ReadFrame()
		if err != nil {
			t.Fatalf("read frame during temp pull: %v", err)
		}
		recv.Handle(typ, payload)
		if typ == MsgFilesDone || typ == MsgFilesAbort {
			break
		}
	}
	res2 := <-resCh2
	if res2.err != "" {
		t.Fatalf("temp pull failed: %s", res2.err)
	}
	batch := filepath.Join(tempBase, strconv.FormatUint(uint64(offer.ID), 10))
	if len(res2.paths) != 2 || res2.paths[0] != filepath.Join(batch, "single.txt") || res2.paths[1] != filepath.Join(batch, "folder") {
		t.Fatalf("temp result paths = %v (batch %s)", res2.paths, batch)
	}
	checkFile(filepath.Join(batch, "folder", "big.bin"), big)
}

func TestFileHubPullOfUnknownOfferAborts(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	hubConn, recvConn := newConn(a), newConn(b)
	var events []TransferEvent
	var mu sync.Mutex
	cb := Callbacks{OnTransfer: func(ev TransferEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}}
	hub := newFileHub(hubConn, cb)
	tempBase := t.TempDir()
	recv := newFileReceiver(tempBase, cb)
	// Minimal hub-side loop: serve every pull request that arrives.
	go func() {
		for {
			typ, payload, err := hubConn.ReadFrame()
			if err != nil {
				return
			}
			if typ != MsgFilePull {
				continue
			}
			var pull FilePull
			if json.Unmarshal(payload, &pull) == nil {
				go hub.Serve(pull.ID)
			}
		}
	}()

	offer := FilesOffer{ID: 42, Files: []FileMeta{{RelPath: "a.txt", Size: 3}}, TotalBytes: 3}
	dest := t.TempDir()
	resCh := recv.BeginPull(offer, dest)
	if err := recvConn.WriteJSON(MsgFilePull, FilePull{ID: 42}); err != nil {
		t.Fatal(err)
	}
	go hub.Serve(42) // unknown offer -> MsgFilesAbort
	typ, payload, err := recvConn.ReadFrame()
	if err != nil || typ != MsgFilesAbort {
		t.Fatalf("expected abort frame, got typ=%d err=%v", typ, err)
	}
	recv.Handle(typ, payload)
	res := <-resCh
	if res.err == "" {
		t.Fatal("expected pull to fail for unknown offer")
	}
	if entries, _ := os.ReadDir(dest); len(entries) != 0 {
		t.Fatalf("dest dir should stay empty, got %v", entries)
	}
}

func TestFileReceiverRejectsTraversal(t *testing.T) {
	recv := newFileReceiver(t.TempDir(), Callbacks{})
	dest := t.TempDir()
	// Even if an unsanitized offer reaches the receiver, nothing may be
	// written outside the batch root.
	offer := FilesOffer{ID: 1, Files: []FileMeta{{RelPath: "../evil.txt", Size: 4}}}
	ch := recv.BeginPull(offer, dest)
	recv.Handle(MsgFileStart, mustJSON(t, FileStart{ID: 1, RelPath: "../evil.txt", Size: 4}))
	recv.Handle(MsgFileData, []byte("evil"))
	recv.Handle(MsgFileEnd, nil)
	recv.Handle(MsgFilesDone, mustJSON(t, FilesDone{ID: 1}))

	res := <-ch
	if res.err == "" {
		t.Fatal("expected the batch to fail without valid files")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dest), "evil.txt")); err == nil {
		t.Fatal("path traversal wrote outside the destination directory")
	}
	if _, err := os.Stat(filepath.Join(dest, "evil.txt")); err == nil {
		t.Fatal("path traversal wrote a file")
	}
}

func TestFilesAbortCleansUpPartialFiles(t *testing.T) {
	recv := newFileReceiver(t.TempDir(), Callbacks{})
	dest := t.TempDir()
	offer := FilesOffer{ID: 2, Files: []FileMeta{
		{RelPath: "dir/a.txt", Size: 10},
		{RelPath: "b.txt", Size: 10},
	}, TotalBytes: 20}
	ch := recv.BeginPull(offer, dest)
	recv.Handle(MsgFileStart, mustJSON(t, FileStart{ID: 2, RelPath: "dir/a.txt", Size: 10}))
	recv.Handle(MsgFileData, []byte("12345"))
	recv.Handle(MsgFileEnd, nil)
	recv.Handle(MsgFileStart, mustJSON(t, FileStart{ID: 2, RelPath: "b.txt", Size: 10}))
	recv.Handle(MsgFileData, []byte("12"))
	recv.Handle(MsgFilesAbort, mustJSON(t, FilesAbort{ID: 2, Reason: "源文件已不存在"}))

	res := <-ch
	if res.err != "源文件已不存在" {
		t.Fatalf("result err = %q", res.err)
	}
	for _, p := range []string{filepath.Join(dest, "dir"), filepath.Join(dest, "b.txt")} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("partial entry %s should have been removed", p)
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// ---- clipboard tests (these touch the real clipboard and restore it) ----

func rawClipboardSnapshot(t *testing.T) clipboardContent {
	t.Helper()
	if err := openClipboard(); err != nil {
		t.Skipf("cannot open clipboard: %v", err)
	}
	c, _ := readClipboardLocked()
	closeClipboard()
	return c
}

func restoreClipboard(c clipboardContent) {
	if err := openClipboard(); err != nil {
		return
	}
	defer closeClipboard()
	switch {
	case len(c.Files) > 0:
		_ = setClipboardFilesLocked(c.Files)
	case c.Text != "":
		_ = setClipboardTextLocked(c.Text)
	case c.Image != nil && len(c.Image.Data) > 0:
		_ = setClipboardImageLocked(*c.Image)
	default:
		procEmptyClipboard.Call()
	}
}

func rawSetText(t *testing.T, s string) {
	t.Helper()
	if err := openClipboard(); err != nil {
		t.Fatalf("open clipboard: %v", err)
	}
	defer closeClipboard()
	if err := setClipboardTextLocked(s); err != nil {
		t.Fatalf("set text: %v", err)
	}
}

func rawSetImage(t *testing.T, img clipboardImage) {
	t.Helper()
	if err := openClipboard(); err != nil {
		t.Fatalf("open clipboard: %v", err)
	}
	defer closeClipboard()
	if err := setClipboardImageLocked(img); err != nil {
		t.Fatalf("set image: %v", err)
	}
}

// makeTestPNG encodes a solid-color w x h PNG for clipboard tests.
func makeTestPNG(t *testing.T, w, h int, r, g, b, a uint8) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			i := img.PixOffset(x, y)
			// 每个像素使用不同亮度，便于检查像素排布。
			img.Pix[i+0] = uint8((int(r) + x*17) & 0xff)
			img.Pix[i+1] = uint8((int(g) + y*29) & 0xff)
			img.Pix[i+2] = b
			img.Pix[i+3] = a
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode test png: %v", err)
	}
	return buf.Bytes()
}

func rawSetFiles(t *testing.T, paths []string) {
	t.Helper()
	if err := openClipboard(); err != nil {
		t.Fatalf("open clipboard: %v", err)
	}
	defer closeClipboard()
	if err := setClipboardFilesLocked(paths); err != nil {
		t.Fatalf("set files: %v", err)
	}
}

func TestClipboardTextRoundTrip(t *testing.T) {
	orig := rawClipboardSnapshot(t)
	defer restoreClipboard(orig)

	changes := make(chan clipboardContent, 8)
	w := StartClipboardWatcher(func(c clipboardContent) { changes <- c })
	defer w.Stop()

	if err := w.SetText("WindowMouseFlow 剪贴板测试 ✓"); err != nil {
		t.Fatalf("SetText: %v", err)
	}
	got := rawClipboardSnapshot(t)
	if got.Text != "WindowMouseFlow 剪贴板测试 ✓" {
		t.Fatalf("clipboard text = %q", got.Text)
	}
	select {
	case c := <-changes:
		t.Fatalf("own SetText must not trigger onChange, got %+v", c)
	case <-time.After(450 * time.Millisecond):
	}

	// Simulate another application changing the clipboard.
	rawSetText(t, "外部应用修改")
	select {
	case c := <-changes:
		if c.Text != "外部应用修改" {
			t.Fatalf("onChange text = %q", c.Text)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watcher did not report external clipboard change")
	}

	// Clearing the clipboard externally also reports an empty change.
	if err := openClipboard(); err != nil {
		t.Fatal(err)
	}
	procEmptyClipboard.Call()
	closeClipboard()
	select {
	case c := <-changes:
		if c.Text != "" || len(c.Files) != 0 {
			t.Fatalf("expected empty content, got %+v", c)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watcher did not report clipboard clear")
	}

	// Clear through the watcher must not trigger onChange.
	if err := w.Clear(); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	select {
	case c := <-changes:
		t.Fatalf("own Clear must not trigger onChange, got %+v", c)
	case <-time.After(400 * time.Millisecond):
	}
}

func TestClipboardFilesRoundTrip(t *testing.T) {
	orig := rawClipboardSnapshot(t)
	defer restoreClipboard(orig)

	tmp := t.TempDir()
	f1 := filepath.Join(tmp, "报告 1.docx")
	f2 := filepath.Join(tmp, "second.txt")
	for _, f := range []string{f1, f2} {
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	changes := make(chan clipboardContent, 8)
	w := StartClipboardWatcher(func(c clipboardContent) { changes <- c })
	defer w.Stop()

	if err := w.SetFiles([]string{f1, f2}); err != nil {
		t.Fatalf("SetFiles: %v", err)
	}
	got := rawClipboardSnapshot(t)
	if len(got.Files) != 2 || got.Files[0] != f1 || got.Files[1] != f2 {
		t.Fatalf("clipboard files = %v", got.Files)
	}
	select {
	case c := <-changes:
		t.Fatalf("own SetFiles must not trigger onChange, got %+v", c)
	case <-time.After(450 * time.Millisecond):
	}

	// Simulate Explorer copying a file: raw CF_HDROP write must be detected.
	rawSetFiles(t, []string{f2})
	select {
	case c := <-changes:
		if len(c.Files) != 1 || c.Files[0] != f2 {
			t.Fatalf("onChange files = %v", c.Files)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watcher did not report external file-list change")
	}
}

func TestClipboardImageRoundTrip(t *testing.T) {
	orig := rawClipboardSnapshot(t)
	defer restoreClipboard(orig)

	changes := make(chan clipboardContent, 8)
	w := StartClipboardWatcher(func(c clipboardContent) { changes <- c })
	defer w.Stop()

	pngData := makeTestPNG(t, 3, 2, 200, 30, 40, 255)
	if err := w.SetImage(clipboardImage{Format: "png", Data: pngData}); err != nil {
		t.Fatalf("SetImage: %v", err)
	}
	got := rawClipboardSnapshot(t)
	if got.Image == nil || got.Image.Format != "png" || !bytes.Equal(got.Image.Data, pngData) {
		t.Fatalf("clipboard image = %+v", got.Image)
	}
	select {
	case c := <-changes:
		t.Fatalf("own SetImage must not trigger onChange, got %+v", c)
	case <-time.After(450 * time.Millisecond):
	}

	// Simulate Snipaste/browser copying an image as registered PNG format.
	png2 := makeTestPNG(t, 5, 4, 10, 180, 60, 255)
	rawSetImage(t, clipboardImage{Format: "png", Data: png2})
	select {
	case c := <-changes:
		if c.Image == nil || c.Image.Format != "png" || !bytes.Equal(c.Image.Data, png2) {
			t.Fatalf("onChange image = %+v", c.Image)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watcher did not report external image change")
	}

	// Applications that only put CF_DIB on the clipboard must be detected too.
	dib, err := pngToDIB(png2)
	if err != nil {
		t.Fatalf("pngToDIB: %v", err)
	}
	rawSetImage(t, clipboardImage{Format: "dib", Data: dib})
	select {
	case c := <-changes:
		if c.Image == nil || c.Image.Format != "dib" || !bytes.Equal(c.Image.Data, dib) {
			t.Fatalf("onChange dib = %+v", c.Image)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watcher did not report external CF_DIB change")
	}
}

func TestPNGToDIBLayout(t *testing.T) {
	pngData := makeTestPNG(t, 2, 2, 10, 20, 30, 255)
	dib, err := pngToDIB(pngData)
	if err != nil {
		t.Fatalf("pngToDIB: %v", err)
	}
	if len(dib) != 40+2*2*4 {
		t.Fatalf("dib len = %d, want %d", len(dib), 40+2*2*4)
	}
	if binary.LittleEndian.Uint32(dib[0:]) != 40 {
		t.Fatalf("biSize = %d", binary.LittleEndian.Uint32(dib[0:]))
	}
	if w := int32(binary.LittleEndian.Uint32(dib[4:])); w != 2 {
		t.Fatalf("biWidth = %d", w)
	}
	if h := int32(binary.LittleEndian.Uint32(dib[8:])); h != 2 {
		t.Fatalf("biHeight = %d", h)
	}
	if bpp := binary.LittleEndian.Uint16(dib[14:]); bpp != 32 {
		t.Fatalf("biBitCount = %d", bpp)
	}
	// 底部行第一个像素对应原图 (0,1)：R=(10)&0xff, G=(20+29)&0xff, B=30。
	if dib[40] != 30 || dib[41] != 20+29 || dib[42] != 10 || dib[43] != 255 {
		t.Fatalf("bottom-left pixel BGRA = %v", dib[40:44])
	}
}
