//go:build windows

package kvm

import (
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// pasteStallTimeout aborts a pull when the peer stops sending frames.
	pasteStallTimeout = 30 * time.Second

	vkV      = 0x56
	vkShift  = 0x10
	vkLShift = 0xA0
	vkRShift = 0xA1
)

// pasteManager keeps a files offer from the peer pending: nothing is
// transferred when the user copies. Only when Ctrl+V is pressed does it pull
// the files:
//   - in File Explorer, directly into the folder shown in the active window;
//   - in any other app, into the temp receive directory, then the files are
//     put on the clipboard and the paste is replayed into the foreground window.
type pasteManager struct {
	conn *Conn
	cb   Callbacks
	clip *ClipboardWatcher
	hub  *fileHub
	recv *fileReceiver

	mu        sync.Mutex
	pending   *FilesOffer
	pulling   bool
	closed    bool
	active    atomic.Bool
	pullingAt atomic.Bool

	pasteCh   chan uintptr
	doneCh    chan struct{}
	closeOnce sync.Once

	// Modifier state, accessed only from the hook thread.
	ctrl, alt, shift bool
}

func newPasteManager(conn *Conn, cb Callbacks, clip *ClipboardWatcher, hub *fileHub, recv *fileReceiver) *pasteManager {
	pm := &pasteManager{
		conn: conn, cb: cb, clip: clip, hub: hub, recv: recv,
		pasteCh: make(chan uintptr, 1),
		doneCh:  make(chan struct{}),
	}
	go pm.worker()
	return pm
}

// Close stops the worker and drops any pending offer.
func (pm *pasteManager) Close() {
	pm.closeOnce.Do(func() {
		pm.mu.Lock()
		pm.closed = true
		pm.pending = nil
		pm.mu.Unlock()
		pm.active.Store(false)
		close(pm.doneCh)
	})
}

// OnOffer handles a files offer announced by the peer (called from readLoop).
// The clipboard is cleared so it reflects "remote files", but nothing is
// transferred yet.
func (pm *pasteManager) OnOffer(offer FilesOffer) {
	clean := FilesOffer{ID: offer.ID}
	for _, f := range offer.Files {
		if len(clean.Files) >= 100000 {
			break
		}
		rel, ok := sanitizeRelPath(f.RelPath)
		if !ok || f.Size < 0 {
			continue
		}
		clean.Files = append(clean.Files, FileMeta{RelPath: rel, Size: f.Size})
		clean.TotalBytes += f.Size
	}
	if len(clean.Files) == 0 {
		pm.cb.log("warn", "收到对端的空文件清单，已忽略")
		return
	}

	pm.mu.Lock()
	if pm.closed {
		pm.mu.Unlock()
		return
	}
	pm.pending = &clean
	pm.mu.Unlock()

	pm.hub.ClearOffers() // our local clipboard is being replaced
	if err := pm.clip.Clear(); err != nil {
		pm.cb.log("warn", "清空本机剪贴板失败: %v", err)
	}
	pm.active.Store(true)

	pm.cb.clipboard(ClipboardEvent{
		Direction: "recv",
		Kind:      "files",
		Preview:   filesPreview(clean.Files),
		Size:      len(clean.Files),
		Time:      time.Now().Format("15:04:05"),
		CopiedAt:  formatCopiedAt(offer.CopiedAt),
	})
	pm.cb.log("info", "收到对端文件清单: %d 个文件, %s（尚未传输；在资源管理器按 Ctrl+V 时直接下载到当前文件夹）", len(clean.Files), humanBytes(clean.TotalBytes))
	pm.cb.transfer(TransferEvent{Direction: "recv", State: "pending", Index: 1, Count: len(clean.Files), Current: clean.Files[0].RelPath, BytesTotal: clean.TotalBytes})
}

// HasPending reports whether the local clipboard currently represents a
// pending remote file offer (OnOffer cleared the OS clipboard for it).
func (pm *pasteManager) HasPending() bool {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	return pm.pending != nil
}

// ClearPending drops the pending offer (the clipboard was replaced or the
// session ended).
func (pm *pasteManager) ClearPending(emitCancelled bool) {
	pm.mu.Lock()
	p := pm.pending
	pm.pending = nil
	closed := pm.closed
	pm.mu.Unlock()
	pm.active.Store(false)
	if p != nil && emitCancelled && !closed {
		pm.cb.transfer(TransferEvent{Direction: "recv", State: "cancelled", Index: 1, Count: len(p.Files), Current: p.Files[0].RelPath, BytesTotal: p.TotalBytes})
	}
}

// trackModifiers updates modifier state; must be called for every key event
// on the hook thread.
func (pm *pasteManager) trackModifiers(ev KeyEvent) {
	switch ev.VK {
	case vkControl, vkLControl, vkRControl:
		pm.ctrl = !ev.Up
	case vkMenu, vkLMenu, vkRMenu:
		pm.alt = !ev.Up
	case vkShift, vkLShift, vkRShift:
		pm.shift = !ev.Up
	}
}

func (pm *pasteManager) resetModifiers() {
	pm.ctrl, pm.alt, pm.shift = false, false, false
}

// handleKey is called from the low-level keyboard hook for every key event.
// While a remote file offer is pending it swallows Ctrl+V and wakes the worker;
// it returns true when the event must be blocked.
func (pm *pasteManager) handleKey(ev KeyEvent) bool {
	pm.trackModifiers(ev)
	if ev.Up || ev.VK != vkV {
		return false
	}
	if !pm.active.Load() || !pm.ctrl || pm.alt || pm.shift {
		return false
	}
	hwnd := foregroundWindowFn()
	if hwnd == 0 || isOwnWindowFn(hwnd) {
		return false
	}
	// Swallow the key in any case; only the first press queues a paste.
	if pm.pullingAt.Load() {
		return true
	}
	select {
	case pm.pasteCh <- hwnd:
	default:
	}
	return true
}

// handleClientKey is the client's hook handler. Keys injected from the server
// are treated like physical keys; our own synthesized paste keys pass through.
func (pm *pasteManager) handleClientKey(ev KeyEvent) bool {
	if ev.Injected && ev.Extra != extraInfoForwarded {
		return false
	}
	return pm.handleKey(ev)
}

func (pm *pasteManager) worker() {
	for {
		select {
		case <-pm.doneCh:
			return
		case hwnd := <-pm.pasteCh:
			pm.handlePaste(hwnd)
		}
	}
}

func (pm *pasteManager) handlePaste(hwnd uintptr) {
	pm.mu.Lock()
	if pm.closed || pm.pending == nil || pm.pulling {
		pm.mu.Unlock()
		return
	}
	offer := *pm.pending
	pm.pulling = true
	pm.pullingAt.Store(true)
	pm.mu.Unlock()
	defer func() {
		pm.mu.Lock()
		pm.pulling = false
		pm.mu.Unlock()
		pm.pullingAt.Store(false)
	}()

	// In File Explorer the files go straight into the folder the window shows.
	destDir, _ := explorerFolderFn(hwnd)
	tempMode := destDir == ""

	resCh := pm.recv.BeginPull(offer, destDir)
	pm.cb.transfer(TransferEvent{Direction: "recv", State: "start", Index: 1, Count: len(offer.Files), Current: offer.Files[0].RelPath, BytesTotal: offer.TotalBytes})
	if err := pm.conn.WriteJSON(MsgFilePull, FilePull{ID: offer.ID}); err != nil {
		pm.recv.CancelPull(offer.ID, "发送拉取请求失败: "+err.Error())
		return
	}

	stall := time.NewTicker(time.Second)
	defer stall.Stop()
	var res recvResult
waitLoop:
	for {
		select {
		case res = <-resCh:
			break waitLoop
		case <-pm.doneCh:
			return
		case <-stall.C:
			if time.Since(pm.recv.LastActivity()) > pasteStallTimeout {
				pm.recv.CancelPull(offer.ID, "等待对端响应超时")
				res = <-resCh
				break waitLoop
			}
		}
	}

	if res.err != "" {
		// The offer is unusable (source files gone, timeout, ...).
		pm.ClearPending(true)
		return
	}
	if !tempMode {
		pm.cb.log("info", "文件已直接下载到 %s（%d 个文件, %s）", destDir, len(offer.Files), humanBytes(offer.TotalBytes))
		return
	}

	// Generic app: materialize on the clipboard and replay the paste.
	pm.ClearPending(false)
	if err := pm.clip.SetFiles(res.paths); err != nil {
		pm.cb.log("error", "写入文件剪贴板失败: %v", err)
		return
	}
	pm.cb.log("info", "文件已下载到 %s 并放入剪贴板", filepath.Dir(res.paths[0]))
	if foregroundWindowFn() == hwnd {
		injectSyntheticPasteFn()
	} else {
		pm.cb.log("info", "前台窗口已变化，请在目标程序中按 Ctrl+V 粘贴")
	}
}

func filesPreview(files []FileMeta) string {
	if len(files) == 0 {
		return ""
	}
	if len(files) == 1 {
		return files[0].RelPath
	}
	return fmt.Sprintf("%s 等 %d 项", baseName(files[0].RelPath), len(files))
}
