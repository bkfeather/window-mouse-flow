//go:build windows

package kvm

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Clipboard sync is switch-based: each machine keeps its own clipboard while
// the user works on it, and the clipboard of the screen being left is copied
// to the screen being entered at every cursor switch.
//
//   - server -> client (cursor enters the client): the server reads its own
//     clipboard and pushes it to the client;
//   - client -> server (cursor leaves the client): the server sends
//     MsgClipboardRequest and the client answers with its current clipboard.
//
// Text is written to the destination clipboard directly. Files are announced
// as metadata only (same lazy flow as before): the destination clipboard is
// cleared and pressing Ctrl+V pulls the contents from the source.
//
// Each session remembers the fingerprint and copy time of its own clipboard
// and of what the peer's clipboard is believed to hold. When a fast
// back-and-forth switch finds the same content on both sides, the handoff is
// skipped so the same clipboard item is not copied repeatedly.

// clipSyncState tracks the local clipboard fingerprint/copy time and the last
// known peer clipboard fingerprint/copy time.
type clipSyncState struct {
	mu     sync.Mutex
	ownFP  string
	ownAt  time.Time
	peerFP string
	peerAt time.Time
}

// clipboardFingerprint returns a stable identity for a clipboard snapshot, or
// "" when the clipboard is empty / holds an unsupported format.
func clipboardFingerprint(c clipboardContent) string {
	if len(c.Files) > 0 {
		h := sha256.New()
		h.Write([]byte("files\x00"))
		for _, p := range c.Files {
			h.Write([]byte(strings.ToLower(filepath.Clean(p))))
			h.Write([]byte{0})
		}
		return "f:" + hex.EncodeToString(h.Sum(nil))
	}
	if c.Text != "" {
		sum := sha256.Sum256([]byte(c.Text))
		return "t:" + hex.EncodeToString(sum[:])
	}
	if c.Image != nil && len(c.Image.Data) > 0 {
		// 指纹只按图片字节计算：CF_DIB 与 CF_DIBV5 可能携带相同字节，PNG 在
		// 接收端也会同时写入 PNG 与解码后的 CF_DIB，忽略格式标签可避免切屏
		// 时把同一张图片误判为新内容而重复同步。
		h := sha256.New()
		h.Write([]byte("image\x00"))
		h.Write(c.Image.Data)
		return "i:" + hex.EncodeToString(h.Sum(nil))
	}
	return ""
}

// filesOfferFingerprint identifies a received file offer (relative paths as
// announced by the peer). It is kept separate from local file fingerprints
// (which use absolute paths) to avoid false matches.
func filesOfferFingerprint(offer FilesOffer) string {
	h := sha256.New()
	h.Write([]byte("offer\x00"))
	for _, f := range offer.Files {
		h.Write([]byte(strings.ToLower(f.RelPath)))
		h.Write([]byte{0})
	}
	return "o:" + hex.EncodeToString(h.Sum(nil))
}

// observeOwn records a local clipboard change and reports whether the content
// fingerprint changed. Repeat copying of identical content keeps the earlier
// copy time and returns false, so callers can keep existing file offers valid.
func (st *clipSyncState) observeOwn(fp string, at time.Time) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if at.IsZero() {
		at = time.Now()
	}
	if st.ownFP == fp {
		return false
	}
	st.ownFP, st.ownAt = fp, at
	return true
}

func (st *clipSyncState) setOwn(fp string, at time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if at.IsZero() {
		at = time.Now()
	}
	st.ownFP, st.ownAt = fp, at
}

func (st *clipSyncState) setPeer(fp string, at time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if at.IsZero() {
		at = time.Now()
	}
	st.peerFP, st.peerAt = fp, at
}

func (st *clipSyncState) peer() (string, time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.peerFP, st.peerAt
}

// syncOwnFromSnapshot reconciles the tracked local clipboard with a snapshot
// taken at a screen switch (the watcher may not have polled the latest change
// yet) and returns the fingerprint and copy time of the snapshot.
func (st *clipSyncState) syncOwnFromSnapshot(c clipboardContent, observedAt time.Time) (string, time.Time) {
	fp := clipboardFingerprint(c)
	if fp == "" {
		return "", time.Time{}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.ownFP != fp {
		if observedAt.IsZero() {
			observedAt = time.Now()
		}
		st.ownFP, st.ownAt = fp, observedAt
	}
	return fp, st.ownAt
}

// clipTask identifies one clipboard handoff operation triggered by a screen
// switch.
type clipTask uint8

const (
	clipTaskPushToClient  clipTask = iota + 1 // 服务端：把本机剪贴板推送给被控端
	clipTaskRequestClient                     // 服务端：请求被控端回传当前剪贴板
	clipTaskRespondServer                     // 被控端：响应 ClipboardRequest，回传当前剪贴板
)

// clipWorker serializes clipboard handoff operations triggered by screen
// switches: only one clipboard copy/detection runs at a time. Switch requests
// arriving while an operation is running are coalesced to the latest direction,
// so after the current operation finishes the worker reads the old screen's
// clipboard at that moment and copies it to the current screen. Even rapid
// back-and-forth switching never runs two clipboard operations concurrently and
// never queues stale work.
type clipJob struct {
	task clipTask
	fn   func() // 非 nil 表示收到的剪贴板帧应用任务（FIFO，不合并）
}

type clipWorker struct {
	mu        sync.Mutex
	cond      *sync.Cond
	queue     []clipJob
	closed    bool
	done      chan struct{}
	runSwitch func(clipTask)
	runApply  func(func())
}

func newClipWorker(runSwitch func(clipTask), runApply func(func())) *clipWorker {
	w := &clipWorker{done: make(chan struct{}), runSwitch: runSwitch, runApply: runApply}
	w.cond = sync.NewCond(&w.mu)
	go w.loop()
	return w
}

// submit requests a handoff operation. If the worker is busy, the request stays
// pending and a newer switch direction replaces an older pending one (only
// when the last queued job is also a switch task, preserving FIFO with apply
// jobs).
func (w *clipWorker) submit(task clipTask) {
	w.mu.Lock()
	if !w.closed {
		if n := len(w.queue); n > 0 && w.queue[n-1].fn == nil {
			w.queue[n-1].task = task
		} else {
			w.queue = append(w.queue, clipJob{task: task})
		}
	}
	w.mu.Unlock()
	w.cond.Signal()
}

// submitApply queues a clipboard frame application job in FIFO order.
func (w *clipWorker) submitApply(fn func()) {
	w.mu.Lock()
	if !w.closed {
		w.queue = append(w.queue, clipJob{fn: fn})
	}
	w.mu.Unlock()
	w.cond.Signal()
}

func (w *clipWorker) loop() {
	defer close(w.done)
	for {
		w.mu.Lock()
		for !w.closed && len(w.queue) == 0 {
			w.cond.Wait()
		}
		if w.closed {
			w.mu.Unlock()
			return
		}
		job := w.queue[0]
		w.queue = w.queue[1:]
		w.mu.Unlock()
		if job.fn != nil {
			w.runApply(job.fn)
		} else {
			w.runSwitch(job.task)
		}
	}
}

// close stops the worker and waits for the in-flight clipboard operation (if
// any) to finish before returning.
func (w *clipWorker) close() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	w.queue = nil
	w.mu.Unlock()
	w.cond.Signal()
	<-w.done
}

// submitClip queues a switch-triggered clipboard operation on the serial
// worker. Nil-safe so input-state unit tests can call enterRemote/leaveRemote
// without a full session.
func (s *serverSession) submitClip(task clipTask) {
	if s.clipWorker != nil {
		s.clipWorker.submit(task)
	}
}

func (s *serverSession) submitClipApply(fn func()) {
	if s.clipWorker != nil {
		s.clipWorker.submitApply(fn)
	} else {
		fn()
	}
}

func (s *serverSession) runClipTask(task clipTask) {
	switch task {
	case clipTaskPushToClient:
		s.handoffClipboardToClient()
	case clipTaskRequestClient:
		s.requestClientClipboard()
	}
}

func (cs *clientSession) submitClip(task clipTask) {
	if cs.clipWorker != nil {
		cs.clipWorker.submit(task)
	}
}

func (cs *clientSession) submitClipApply(fn func()) {
	if cs.clipWorker != nil {
		cs.clipWorker.submitApply(fn)
	} else {
		fn()
	}
}

func (cs *clientSession) runClipTask(task clipTask) {
	if task == clipTaskRespondServer {
		cs.handoffClipboardToServer()
	}
}

func timeFromMillis(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

// formatCopiedAt formats a source-side copy time carried in a protocol frame.
func formatCopiedAt(ms int64) string {
	t := timeFromMillis(ms)
	if t.IsZero() {
		return ""
	}
	return t.Format("15:04:05")
}

func formatClock(t time.Time) string {
	if t.IsZero() {
		return "未知"
	}
	return t.Format("15:04:05")
}

// decodeClipboardText decodes a MsgClipboardText payload. Frames without the
// JSON envelope (raw UTF-8 text) are accepted for robustness/tests.
func decodeClipboardText(payload []byte) (string, time.Time) {
	var ct ClipboardText
	if err := json.Unmarshal(payload, &ct); err == nil && ct.Text != "" {
		return ct.Text, timeFromMillis(ct.CopiedAt)
	}
	return string(payload), time.Time{}
}

const (
	clipImageFormatDIB      byte = 1
	clipImageFormatDIBV5    byte = 2
	clipImageFormatPNG      byte = 3
	clipboardImageHeaderLen      = 9 // [format:1][copiedAt:int64 LE millis]
)

func clipboardImageFormatCode(format string) (byte, bool) {
	switch format {
	case "dib":
		return clipImageFormatDIB, true
	case "dibv5":
		return clipImageFormatDIBV5, true
	case "png":
		return clipImageFormatPNG, true
	}
	return 0, false
}

func clipboardImageFormatName(code byte) (string, bool) {
	switch code {
	case clipImageFormatDIB:
		return "dib", true
	case clipImageFormatDIBV5:
		return "dibv5", true
	case clipImageFormatPNG:
		return "png", true
	}
	return "", false
}

func encodeClipboardImage(img clipboardImage, copiedAt time.Time) ([]byte, error) {
	code, ok := clipboardImageFormatCode(img.Format)
	if !ok {
		return nil, fmt.Errorf("不支持的图片剪贴板格式: %s", img.Format)
	}
	if len(img.Data) == 0 {
		return nil, errors.New("图片数据为空")
	}
	if len(img.Data)+clipboardImageHeaderLen > MaxFrameSize {
		return nil, fmt.Errorf("图片过大 (%d 字节)，超过单帧上限", len(img.Data))
	}
	buf := make([]byte, clipboardImageHeaderLen+len(img.Data))
	buf[0] = code
	binary.LittleEndian.PutUint64(buf[1:clipboardImageHeaderLen], uint64(copiedAt.UnixMilli()))
	copy(buf[clipboardImageHeaderLen:], img.Data)
	return buf, nil
}

func decodeClipboardImage(payload []byte) (clipboardImage, time.Time, error) {
	if len(payload) < clipboardImageHeaderLen {
		return clipboardImage{}, time.Time{}, errors.New("图片帧过短")
	}
	format, ok := clipboardImageFormatName(payload[0])
	if !ok {
		return clipboardImage{}, time.Time{}, fmt.Errorf("未知的图片格式码: %d", payload[0])
	}
	ms := int64(binary.LittleEndian.Uint64(payload[1:clipboardImageHeaderLen]))
	data := payload[clipboardImageHeaderLen:]
	if len(data) == 0 {
		return clipboardImage{}, time.Time{}, errors.New("图片数据为空")
	}
	return clipboardImage{Format: format, Data: data}, timeFromMillis(ms), nil
}

// pushClipboard copies one clipboard snapshot to the peer. Empty or
// unsupported content is not propagated, so switching screens never wipes the
// destination clipboard.
func pushClipboard(conn *Conn, hub *fileHub, cb Callbacks, c clipboardContent, copiedAt time.Time) bool {
	if len(c.Files) > 0 {
		cb.clipboard(clipboardSummaryAt("send", c, copiedAt))
		hub.Announce(c.Files, copiedAt)
		return true
	}
	if c.Image != nil && len(c.Image.Data) > 0 {
		if copiedAt.IsZero() {
			copiedAt = time.Now()
		}
		payload, err := encodeClipboardImage(*c.Image, copiedAt)
		if err != nil {
			cb.log("warn", "发送剪贴板图片失败: %v", err)
			return false
		}
		if err := conn.WriteFrame(MsgClipboardImage, payload); err != nil {
			cb.log("warn", "发送剪贴板图片失败: %v", err)
			return false
		}
		cb.clipboard(clipboardSummaryAt("send", c, copiedAt))
		return true
	}
	if c.Text != "" {
		if len(c.Text) > maxClipboardText {
			cb.log("warn", "剪贴板文本过大 (%d 字节)，已跳过同步", len(c.Text))
			return false
		}
		if copiedAt.IsZero() {
			copiedAt = time.Now()
		}
		if err := conn.WriteJSON(MsgClipboardText, ClipboardText{Text: c.Text, CopiedAt: copiedAt.UnixMilli()}); err != nil {
			cb.log("warn", "发送剪贴板文本失败: %v", err)
			return false
		}
		cb.clipboard(clipboardSummaryAt("send", c, copiedAt))
		return true
	}
	return false
}

// handoffClipboardToClient pushes the server's current clipboard to the
// client when the cursor enters the client screen. If the server clipboard is
// a pending remote file offer originally copied on the client, the client
// already owns that clipboard, so nothing is sent.
func (s *serverSession) handoffClipboardToClient() {
	select {
	case <-s.done:
		return
	default:
	}
	if s.conn == nil || s.clip == nil || s.hub == nil || s.paste == nil {
		return
	}
	if s.paste.HasPending() {
		return
	}
	c, err := s.clip.Snapshot()
	if err != nil {
		s.cb().log("warn", "切换屏幕读取本机剪贴板失败: %v", err)
		return
	}
	fp, ownAt := s.clipState.syncOwnFromSnapshot(c, s.clip.LastChange())
	if fp == "" {
		return
	}
	peerFP, _ := s.clipState.peer()
	if fp == peerFP {
		s.cb().log("info", "切屏剪贴板：被控端已持有相同内容（复制于 %s），跳过重复同步", formatClock(ownAt))
		return
	}
	if pushClipboard(s.conn, s.hub, s.cb(), c, ownAt) {
		s.clipState.setPeer(fp, ownAt)
		if len(c.Files) > 0 {
			s.cb().log("info", "已随切屏把本机剪贴板文件清单同步到被控端（复制于 %s，粘贴时传输内容）", formatClock(ownAt))
		} else if c.Image != nil {
			s.cb().log("info", "已随切屏把本机剪贴板图片同步到被控端（%s，复制于 %s）", strings.ToUpper(c.Image.Format), formatClock(ownAt))
		} else {
			s.cb().log("info", "已随切屏把本机剪贴板文本同步到被控端（复制于 %s）", formatClock(ownAt))
		}
	}
}

// requestClientClipboard asks the client for its current clipboard when the
// cursor leaves the client screen and returns to the server.
func (s *serverSession) requestClientClipboard() {
	select {
	case <-s.done:
		return
	default:
	}
	if s.conn == nil {
		return
	}
	if err := s.conn.WriteFrame(MsgClipboardRequest, nil); err != nil {
		s.cb().log("warn", "请求被控端同步剪贴板失败: %v", err)
	}
}

// handoffClipboardToServer answers MsgClipboardRequest: the client's current
// clipboard is copied to the server. If the client clipboard is a pending
// remote file offer announced by the server, the server already has that
// clipboard, so nothing is sent.
func (cs *clientSession) handoffClipboardToServer() {
	select {
	case <-cs.done:
		return
	default:
	}
	if cs.conn == nil || cs.clip == nil || cs.hub == nil || cs.paste == nil {
		return
	}
	if cs.paste.HasPending() {
		return
	}
	c, err := cs.clip.Snapshot()
	if err != nil {
		cs.cli.cb.log("warn", "切换屏幕读取本机剪贴板失败: %v", err)
		return
	}
	fp, ownAt := cs.clipState.syncOwnFromSnapshot(c, cs.clip.LastChange())
	if fp == "" {
		return
	}
	peerFP, _ := cs.clipState.peer()
	if fp == peerFP {
		cs.cli.cb.log("info", "切屏剪贴板：主控端已持有相同内容（复制于 %s），跳过重复同步", formatClock(ownAt))
		return
	}
	if pushClipboard(cs.conn, cs.hub, cs.cli.cb, c, ownAt) {
		cs.clipState.setPeer(fp, ownAt)
		if len(c.Files) > 0 {
			cs.cli.cb.log("info", "已随切屏把本机剪贴板文件清单同步到主控端（复制于 %s，粘贴时传输内容）", formatClock(ownAt))
		} else if c.Image != nil {
			cs.cli.cb.log("info", "已随切屏把本机剪贴板图片同步到主控端（%s，复制于 %s）", strings.ToUpper(c.Image.Format), formatClock(ownAt))
		} else {
			cs.cli.cb.log("info", "已随切屏把本机剪贴板文本同步到主控端（复制于 %s）", formatClock(ownAt))
		}
	}
}
