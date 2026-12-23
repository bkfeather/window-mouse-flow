package kvm

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const progressInterval = 120 * time.Millisecond

type sendItem struct {
	abs  string
	rel  string
	size int64
}

// collectFiles expands files and directories into a flat, ordered file list.
// rel is relative to the copied root so the receiver can recreate the layout.
func collectFiles(paths []string) []sendItem {
	var items []sendItem
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		if info.IsDir() {
			root := p
			relBase := filepath.Dir(root)
			_ = filepath.WalkDir(root, func(cur string, d fs.DirEntry, werr error) error {
				if werr != nil {
					return nil
				}
				if d.IsDir() || !d.Type().IsRegular() {
					return nil
				}
				fi, ierr := d.Info()
				if ierr != nil {
					return nil
				}
				rel, rerr := filepath.Rel(relBase, cur)
				if rerr != nil {
					return nil
				}
				items = append(items, sendItem{abs: cur, rel: filepath.ToSlash(rel), size: fi.Size()})
				return nil
			})
		} else if info.Mode().IsRegular() {
			items = append(items, sendItem{abs: p, rel: filepath.Base(p), size: info.Size()})
		}
	}
	return items
}

// sanitizeRelPath validates a peer supplied relative path and rejects
// absolute paths, drive letters and ".." traversal.
func sanitizeRelPath(p string) (string, bool) {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimSpace(p)
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, ":") {
		return "", false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", false
		}
	}
	clean := path.Clean(p)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", false
	}
	for _, seg := range strings.Split(clean, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
	}
	return clean, true
}

// fileHub owns the batches announced from the local clipboard. Copying files
// only sends their metadata (FilesOffer); the contents are streamed later,
// when the peer asks for them with MsgFilePull after a paste.
type hubOffer struct {
	items  []sendItem
	served bool // at least one pull streamed this batch
}

type fileHub struct {
	conn *Conn
	cb   Callbacks

	mu      sync.Mutex
	nextID  uint32
	offers  map[uint32]*hubOffer
	serveMu sync.Mutex // serializes outgoing file streams
}

func newFileHub(conn *Conn, cb Callbacks) *fileHub {
	return &fileHub{conn: conn, cb: cb, offers: map[uint32]*hubOffer{}}
}

// Announce collects the copied files and sends only their metadata to the peer.
// copiedAt is the source-side copy time carried in the offer (optional).
func (h *fileHub) Announce(paths []string, copiedAt time.Time) {
	items := collectFiles(paths)
	if len(items) == 0 {
		h.cb.log("warn", "复制的文件不存在或为空，已跳过")
		return
	}
	offer := FilesOffer{Files: make([]FileMeta, 0, len(items))}
	for _, it := range items {
		offer.Files = append(offer.Files, FileMeta{RelPath: it.rel, Size: it.size})
		offer.TotalBytes += it.size
	}
	if !copiedAt.IsZero() {
		offer.CopiedAt = copiedAt.UnixMilli()
	}

	h.mu.Lock()
	h.nextID++
	offer.ID = h.nextID
	// Only the latest copy is kept: the local clipboard holds nothing else.
	h.offers = map[uint32]*hubOffer{offer.ID: {items: items}}
	h.mu.Unlock()

	if err := h.conn.WriteJSON(MsgFilesOffer, offer); err != nil {
		h.cb.log("warn", "发送文件清单失败: %v", err)
		return
	}
	h.cb.log("info", "已发送文件清单: %d 个文件, %s（对端按 Ctrl+V 时才传输内容）", len(items), humanBytes(offer.TotalBytes))
	h.cb.transfer(TransferEvent{Direction: "send", State: "pending", Index: 1, Count: len(items), Current: items[0].rel, BytesTotal: offer.TotalBytes})
}

// ClearOffers forgets announced batches because the local clipboard changed.
func (h *fileHub) ClearOffers() {
	h.mu.Lock()
	if len(h.offers) == 0 {
		h.mu.Unlock()
		return
	}
	var count int
	var total int64
	var cur string
	for _, o := range h.offers {
		if o.served {
			continue // the UI already shows this batch as done
		}
		count += len(o.items)
		for _, it := range o.items {
			total += it.size
		}
		if cur == "" && len(o.items) > 0 {
			cur = o.items[0].rel
		}
	}
	h.offers = map[uint32]*hubOffer{}
	h.mu.Unlock()
	if count > 0 {
		h.cb.transfer(TransferEvent{Direction: "send", State: "cancelled", Index: 1, Count: count, Current: cur, BytesTotal: total})
	}
}

// Serve streams one announced batch to the peer. It is called after
// MsgFilePull arrives (i.e. when the user pasted on the peer).
func (h *fileHub) Serve(id uint32) {
	h.serveMu.Lock()
	defer h.serveMu.Unlock()

	h.mu.Lock()
	o, ok := h.offers[id]
	var items []sendItem
	if ok {
		items = append([]sendItem(nil), o.items...)
	}
	h.mu.Unlock()
	if !ok {
		h.abort(id, "文件清单已过期（剪贴板已变化）")
		return
	}

	// Refresh sizes and make sure every source file is still readable.
	var total int64
	for i := range items {
		fi, err := os.Stat(items[i].abs)
		if err != nil || !fi.Mode().IsRegular() {
			h.abort(id, fmt.Sprintf("源文件已不存在: %s", items[i].abs))
			return
		}
		items[i].size = fi.Size()
		total += fi.Size()
	}

	count := len(items)
	h.cb.transfer(TransferEvent{Direction: "send", State: "start", Index: 1, Count: count, Current: items[0].rel, BytesTotal: total})

	buf := make([]byte, fileChunkSize)
	var done int64
	lastEmit := time.Now()
	fail := func(err error) {
		h.cb.log("warn", "发送文件失败: %v", err)
		h.cb.transfer(TransferEvent{Direction: "send", State: "error", Count: count, BytesDone: done, BytesTotal: total, Message: err.Error()})
	}

	for i, it := range items {
		if err := h.conn.WriteJSON(MsgFileStart, FileStart{ID: id, Index: i, RelPath: it.rel, Size: it.size}); err != nil {
			fail(err)
			return
		}
		if f, err := os.Open(it.abs); err == nil {
			for {
				n, rerr := f.Read(buf)
				if n > 0 {
					if werr := h.conn.WriteFrame(MsgFileData, buf[:n]); werr != nil {
						f.Close()
						fail(werr)
						return
					}
					done += int64(n)
					if time.Since(lastEmit) >= progressInterval {
						lastEmit = time.Now()
						h.cb.transfer(TransferEvent{Direction: "send", State: "progress", Current: it.rel, Index: i + 1, Count: count, BytesDone: done, BytesTotal: total})
					}
				}
				if rerr == io.EOF {
					break
				}
				if rerr != nil {
					h.cb.log("warn", "读取文件 %s 失败: %v", it.abs, rerr)
					break
				}
			}
			f.Close()
		} else {
			h.cb.log("warn", "打开文件 %s 失败: %v", it.abs, err)
		}
		if err := h.conn.WriteFrame(MsgFileEnd, nil); err != nil {
			fail(err)
			return
		}
		lastEmit = time.Now()
		h.cb.transfer(TransferEvent{Direction: "send", State: "progress", Current: it.rel, Index: i + 1, Count: count, BytesDone: done, BytesTotal: total})
	}

	if err := h.conn.WriteJSON(MsgFilesDone, FilesDone{ID: id}); err != nil {
		fail(err)
		return
	}
	h.mu.Lock()
	if cur, ok := h.offers[id]; ok {
		cur.served = true
	}
	h.mu.Unlock()
	h.cb.log("info", "文件发送完成: %d 个文件, %s", count, humanBytes(done))
	h.cb.transfer(TransferEvent{Direction: "send", State: "done", Current: items[count-1].rel, Index: count, Count: count, BytesDone: done, BytesTotal: total})
}

func (h *fileHub) abort(id uint32, reason string) {
	if err := h.conn.WriteJSON(MsgFilesAbort, FilesAbort{ID: id, Reason: reason}); err != nil {
		h.cb.log("warn", "发送中止消息失败: %v", err)
	}
	h.cb.log("warn", "无法发送文件: %s", reason)
	h.cb.transfer(TransferEvent{Direction: "send", State: "error", Message: reason})
}

// recvResult is delivered to the pull waiter when a batch finishes or fails.
type recvResult struct {
	paths []string
	err   string
}

type recvBatch struct {
	id         uint32
	root       string // directory the top-level entries are written into
	temp       bool   // true: root is a fresh directory below baseDir
	offer      FilesOffer
	topMap     map[string]string // original top segment -> final top segment in root
	createdTop []string
	createdSet map[string]bool
	file       *os.File
	meta       FileMeta
	written    int64
	bytesDone  int64
	completed  int
	lastEmit   time.Time
	lastFrame  time.Time
}

// fileReceiver reconstructs batches requested with MsgFilePull. Frames are
// fed from the session read loop; the waiter gets the top-level paths once the
// batch completes.
type fileReceiver struct {
	mu      sync.Mutex
	cb      Callbacks
	baseDir string // temp root used when no destination directory is given
	batch   *recvBatch
	waiters map[uint32]chan recvResult
}

func newFileReceiver(baseDir string, cb Callbacks) *fileReceiver {
	return &fileReceiver{baseDir: baseDir, cb: cb, waiters: map[uint32]chan recvResult{}}
}

// BeginPull prepares the receiver for a batch requested from the peer. When
// destDir is non-empty the files are written directly into that directory
// (top-level name collisions are auto-renamed); otherwise they go into a fresh
// directory below the temp receive root. The returned channel receives the
// top-level paths when the batch completes or fails.
func (r *fileReceiver) BeginPull(offer FilesOffer, destDir string) <-chan recvResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.batch != nil {
		r.abortLocked(r.batch.id, "被新的拉取请求取代", true)
	}
	b := &recvBatch{
		id:         offer.ID,
		offer:      offer,
		topMap:     map[string]string{},
		createdSet: map[string]bool{},
		lastFrame:  time.Now(),
		lastEmit:   time.Now(),
	}
	if destDir != "" {
		b.root = filepath.Clean(destDir)
	} else {
		b.temp = true
		r.removeOtherDirs(offer.ID)
		b.root = filepath.Join(r.baseDir, strconv.FormatUint(uint64(offer.ID), 10))
	}
	r.batch = b
	ch := make(chan recvResult, 1)
	r.waiters[offer.ID] = ch
	return ch
}

// CancelPull aborts an in-progress pull (timeout, failed request, ...).
func (r *fileReceiver) CancelPull(id uint32, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.abortLocked(id, reason, true)
}

// LastActivity reports when the current batch last made progress. It returns
// the current time when no batch is active.
func (r *fileReceiver) LastActivity() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.batch == nil {
		return time.Now()
	}
	return r.batch.lastFrame
}

// Handle processes one file-transfer frame. Frames must be delivered in order.
func (r *fileReceiver) Handle(t MsgType, payload []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.batch
	switch t {
	case MsgFileStart:
		var start FileStart
		if err := json.Unmarshal(payload, &start); err != nil {
			r.cb.log("warn", "解析文件信息失败: %v", err)
			return
		}
		if b == nil || (start.ID != 0 && start.ID != b.id) {
			return
		}
		r.startFileLocked(b, start)

	case MsgFileData:
		if b == nil || b.file == nil {
			return
		}
		n, err := b.file.Write(payload)
		if err != nil {
			r.cb.log("error", "写入文件失败: %v", err)
			b.file.Close()
			b.file = nil
			return
		}
		b.written += int64(n)
		b.bytesDone += int64(n)
		b.lastFrame = time.Now()
		if time.Since(b.lastEmit) >= progressInterval {
			b.lastEmit = time.Now()
			r.progressLocked(b)
		}

	case MsgFileEnd:
		if b == nil {
			return
		}
		b.lastFrame = time.Now()
		meta := b.meta
		written := b.written
		if b.file != nil {
			b.file.Close()
			b.file = nil
		}
		b.completed++
		if written != meta.Size {
			r.cb.log("warn", "文件 %s 不完整 (%d/%d 字节)", meta.RelPath, written, meta.Size)
		}
		r.progressLocked(b)

	case MsgFilesDone:
		var done FilesDone
		if err := json.Unmarshal(payload, &done); err != nil {
			r.cb.log("warn", "解析完成消息失败: %v", err)
			return
		}
		if b == nil || (done.ID != 0 && done.ID != b.id) {
			return
		}
		r.finishLocked(b)

	case MsgFilesAbort:
		var ab FilesAbort
		if err := json.Unmarshal(payload, &ab); err != nil {
			return
		}
		if b == nil || ab.ID != b.id {
			return
		}
		r.abortLocked(b.id, ab.Reason, true)
	}
}

func (r *fileReceiver) startFileLocked(b *recvBatch, start FileStart) {
	if b.file != nil {
		b.file.Close()
		b.file = nil
	}
	b.written = 0
	b.meta = FileMeta{RelPath: start.RelPath, Size: start.Size}
	b.lastFrame = time.Now()

	rel, ok := sanitizeRelPath(start.RelPath)
	if !ok {
		r.cb.log("warn", "拒绝不安全的文件路径: %q", start.RelPath)
		return
	}
	segs := strings.Split(rel, "/")
	top := segs[0]
	isDir := len(segs) > 1

	finalTop, ok := b.topMap[top]
	if !ok {
		if b.temp {
			finalTop = top
		} else {
			finalTop = uniqueTopName(b.root, top, isDir)
		}
		b.topMap[top] = finalTop
		topPath := filepath.Join(b.root, finalTop)
		if !b.createdSet[topPath] {
			b.createdSet[topPath] = true
			b.createdTop = append(b.createdTop, topPath)
		}
	}

	target := filepath.Join(b.root, finalTop)
	if isDir {
		target = filepath.Join(target, filepath.Join(segs[1:]...))
	}
	// Defense in depth: the resolved path must stay inside the batch root.
	rootPrefix := filepath.Clean(b.root) + string(filepath.Separator)
	if !strings.HasPrefix(target, rootPrefix) {
		r.cb.log("warn", "拒绝越界的文件路径: %q", start.RelPath)
		return
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		r.cb.log("error", "创建目录失败: %v", err)
		return
	}
	f, err := os.Create(target)
	if err != nil {
		r.cb.log("error", "创建文件 %s 失败: %v", target, err)
		return
	}
	b.file = f
	b.meta = FileMeta{RelPath: rel, Size: start.Size}
}

// uniqueTopName returns name if dir/name does not exist yet, otherwise the
// first free "name (2).ext", "name (3).ext", ... variant (Explorer style).
func uniqueTopName(dir, name string, isDir bool) string {
	if _, err := os.Lstat(filepath.Join(dir, name)); os.IsNotExist(err) {
		return name
	}
	ext := ""
	base := name
	if !isDir {
		ext = filepath.Ext(name)
		base = strings.TrimSuffix(name, ext)
		if base == "" { // dot files like ".gitignore"
			base, ext = name, ""
		}
	}
	for n := 2; n < 100000; n++ {
		cand := fmt.Sprintf("%s (%d)%s", base, n, ext)
		if _, err := os.Lstat(filepath.Join(dir, cand)); os.IsNotExist(err) {
			return cand
		}
	}
	return fmt.Sprintf("%s (%d)%s", base, time.Now().UnixNano(), ext)
}

func (r *fileReceiver) progressLocked(b *recvBatch) {
	count := len(b.offer.Files)
	idx := b.completed + 1
	if idx > count {
		idx = max(count, 1)
	}
	r.cb.transfer(TransferEvent{Direction: "recv", State: "progress", Current: b.meta.RelPath, Index: idx, Count: count, BytesDone: b.bytesDone, BytesTotal: b.offer.TotalBytes})
}

// abortLocked aborts the active batch, removes everything it created and
// notifies the waiter.
func (r *fileReceiver) abortLocked(id uint32, reason string, emit bool) {
	b := r.batch
	if b == nil || (id != 0 && b.id != id) {
		return
	}
	if b.file != nil {
		b.file.Close()
		b.file = nil
	}
	if b.temp {
		_ = os.RemoveAll(b.root)
	} else {
		for _, p := range b.createdTop {
			_ = os.RemoveAll(p)
		}
	}
	r.batch = nil
	ch := r.waiters[b.id]
	delete(r.waiters, b.id)
	if ch != nil {
		ch <- recvResult{err: reason}
	}
	if emit {
		r.cb.log("warn", "文件接收失败: %s", reason)
		r.cb.transfer(TransferEvent{Direction: "recv", State: "error", Count: len(b.offer.Files), BytesDone: b.bytesDone, BytesTotal: b.offer.TotalBytes, Message: reason})
	}
}

func (r *fileReceiver) finishLocked(b *recvBatch) {
	if b.file != nil {
		b.file.Close()
		b.file = nil
	}
	r.batch = nil

	// Top-level entries that result from this batch, in first-seen order.
	seen := map[string]bool{}
	var top []string
	for _, m := range b.offer.Files {
		rel, ok := sanitizeRelPath(m.RelPath)
		if !ok {
			continue
		}
		segs := strings.Split(rel, "/")
		finalTop, ok := b.topMap[segs[0]]
		if !ok {
			continue
		}
		p := filepath.Join(b.root, finalTop)
		if seen[p] {
			continue
		}
		seen[p] = true
		if _, err := os.Stat(p); err != nil {
			continue
		}
		top = append(top, p)
	}

	count := len(b.offer.Files)
	ch := r.waiters[b.id]
	delete(r.waiters, b.id)
	if len(top) == 0 {
		reason := "没有收到任何文件"
		if ch != nil {
			ch <- recvResult{err: reason}
		}
		r.cb.log("warn", "文件接收结束，但%s", reason)
		r.cb.transfer(TransferEvent{Direction: "recv", State: "error", Count: count, BytesDone: b.bytesDone, BytesTotal: b.offer.TotalBytes, Message: reason})
		return
	}
	if ch != nil {
		ch <- recvResult{paths: top}
	}
	if count == 0 {
		count = 1
	}
	r.cb.transfer(TransferEvent{Direction: "recv", State: "done", Current: b.offer.Files[count-1].RelPath, Index: count, Count: count, BytesDone: b.bytesDone, BytesTotal: b.offer.TotalBytes})
}

// removeOtherDirs deletes previously received temp batches so they don't pile
// up in the temp directory.
func (r *fileReceiver) removeOtherDirs(keepID uint32) {
	keep := strconv.FormatUint(uint64(keepID), 10)
	entries, err := os.ReadDir(r.baseDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() && e.Name() != keep {
			_ = os.RemoveAll(filepath.Join(r.baseDir, e.Name()))
		}
	}
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return strconv.FormatInt(n, 10) + " B"
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return strconv.FormatFloat(float64(n)/float64(div), 'f', 1, 64) + " " + string("KMGTPE"[exp]) + "iB"
}

// clipboardSummary builds a ClipboardEvent for a clipboard content snapshot.
func clipboardSummary(direction string, c clipboardContent) ClipboardEvent {
	ev := ClipboardEvent{Direction: direction, Time: time.Now().Format("15:04:05"), Preview: c.preview()}
	if len(c.Files) > 0 {
		ev.Kind = "files"
		ev.Size = len(c.Files)
	} else if c.Image != nil && len(c.Image.Data) > 0 {
		ev.Kind = "image"
		ev.Size = len(c.Image.Data)
	} else {
		ev.Kind = "text"
		ev.Size = len([]rune(c.Text))
	}
	return ev
}

// clipboardSummaryAt builds a ClipboardEvent that also carries the source-side
// copy time.
func clipboardSummaryAt(direction string, c clipboardContent, copiedAt time.Time) ClipboardEvent {
	ev := clipboardSummary(direction, c)
	if !copiedAt.IsZero() {
		ev.CopiedAt = copiedAt.Format("15:04:05")
	}
	return ev
}
