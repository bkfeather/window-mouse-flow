//go:build windows

package kvm

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"
)

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")

	procOpenClipboard              = user32.NewProc("OpenClipboard")
	procCloseClipboard             = user32.NewProc("CloseClipboard")
	procEmptyClipboard             = user32.NewProc("EmptyClipboard")
	procGetClipboardData           = user32.NewProc("GetClipboardData")
	procSetClipboardData           = user32.NewProc("SetClipboardData")
	procIsClipboardFormatAvailable = user32.NewProc("IsClipboardFormatAvailable")
	procGetClipboardSequenceNumber = user32.NewProc("GetClipboardSequenceNumber")
	procRegisterClipboardFormatW   = user32.NewProc("RegisterClipboardFormatW")

	procGlobalAlloc  = kernel32.NewProc("GlobalAlloc")
	procGlobalLock   = kernel32.NewProc("GlobalLock")
	procGlobalUnlock = kernel32.NewProc("GlobalUnlock")
	procGlobalSize   = kernel32.NewProc("GlobalSize")
	procGlobalFree   = kernel32.NewProc("GlobalFree")

	procDragQueryFileW = shell32.NewProc("DragQueryFileW")
)

const (
	cfUnicodeText = 13
	cfHDrop       = 15
	gmemMoveable  = 0x0002
)

// clipboardContent is what we read from the Windows clipboard.
type clipboardContent struct {
	Files []string
	Text  string
}

// ClipboardWatcher polls the Windows clipboard (cheap sequence-number polling)
// and reports external changes. Writes done through SetText/SetFiles are not
// reported back, which prevents sync echo loops.
type ClipboardWatcher struct {
	mu         sync.Mutex
	lastSeq    uint32
	lastChange time.Time
	onChange   func(clipboardContent)
	stopCh     chan struct{}
	stopOnce   sync.Once
}

// StartClipboardWatcher starts polling the clipboard. onChange is invoked
// synchronously from the polling goroutine for every external change.
func StartClipboardWatcher(onChange func(clipboardContent)) *ClipboardWatcher {
	w := &ClipboardWatcher{
		lastSeq:    clipboardSeq(),
		lastChange: time.Now(),
		onChange:   onChange,
		stopCh:     make(chan struct{}),
	}
	go w.loop()
	return w
}

// Stop stops the watcher.
func (w *ClipboardWatcher) Stop() {
	w.stopOnce.Do(func() { close(w.stopCh) })
}

func clipboardSeq() uint32 {
	r, _, _ := procGetClipboardSequenceNumber.Call()
	return uint32(r)
}

func openClipboard() error {
	for i := 0; i < 25; i++ {
		r, _, _ := procOpenClipboard.Call(0)
		if r != 0 {
			return nil
		}
		time.Sleep(12 * time.Millisecond)
	}
	return errors.New("could not open clipboard (held by another application)")
}

func closeClipboard() {
	procCloseClipboard.Call()
}

func (w *ClipboardWatcher) loop() {
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-w.stopCh:
			return
		case <-t.C:
			w.pollOnce()
		}
	}
}

func (w *ClipboardWatcher) pollOnce() {
	w.mu.Lock()
	seq := clipboardSeq()
	if seq == w.lastSeq {
		w.mu.Unlock()
		return
	}
	if err := openClipboard(); err != nil {
		w.mu.Unlock()
		return
	}
	content, _ := readClipboardLocked()
	closeClipboard()
	w.lastSeq = seq
	w.lastChange = time.Now()
	cb := w.onChange
	w.mu.Unlock()
	if cb == nil {
		return
	}
	// An empty content (no text, no file list) means the clipboard was cleared
	// or now holds a format we do not sync; callers still need to know.
	cb(content)
}

// LastChange returns the time the watcher last observed an external copy or
// applied a clipboard write. Windows exposes no copy timestamp, so this is the
// best available approximation of when the latest item was copied.
func (w *ClipboardWatcher) LastChange() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lastChange
}

// Snapshot reads the current clipboard content without touching change
// tracking. It is used at screen switches to copy the "latest item" of the
// screen being left to the other machine.
func (w *ClipboardWatcher) Snapshot() (clipboardContent, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := openClipboard(); err != nil {
		return clipboardContent{}, err
	}
	content, err := readClipboardLocked()
	closeClipboard()
	return content, err
}

// Clear empties the clipboard. The change is not reported to onChange.
func (w *ClipboardWatcher) Clear() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := openClipboard(); err != nil {
		return err
	}
	procEmptyClipboard.Call()
	closeClipboard()
	w.lastSeq = clipboardSeq()
	w.lastChange = time.Now()
	return nil
}

// SetText replaces the clipboard with text. The change is not reported to onChange.
func (w *ClipboardWatcher) SetText(text string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := openClipboard(); err != nil {
		return err
	}
	err := setClipboardTextLocked(text)
	closeClipboard()
	if err != nil {
		return err
	}
	w.lastSeq = clipboardSeq()
	w.lastChange = time.Now()
	return nil
}

// SetFiles replaces the clipboard with a file list (CF_HDROP) so the user can
// paste the files in Explorer. The change is not reported to onChange.
func (w *ClipboardWatcher) SetFiles(paths []string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := openClipboard(); err != nil {
		return err
	}
	err := setClipboardFilesLocked(paths)
	closeClipboard()
	if err != nil {
		return err
	}
	w.lastSeq = clipboardSeq()
	w.lastChange = time.Now()
	return nil
}

// readClipboardLocked reads clipboard content. The clipboard must be open.
// File lists take precedence over text.
func readClipboardLocked() (clipboardContent, error) {
	if ok, _, _ := procIsClipboardFormatAvailable.Call(cfHDrop); ok != 0 {
		if h, _, _ := procGetClipboardData.Call(cfHDrop); h != 0 {
			if files := readHDrop(h); len(files) > 0 {
				return clipboardContent{Files: files}, nil
			}
		}
	}
	if ok, _, _ := procIsClipboardFormatAvailable.Call(cfUnicodeText); ok != 0 {
		if h, _, _ := procGetClipboardData.Call(cfUnicodeText); h != 0 {
			if p, _, _ := procGlobalLock.Call(h); p != 0 {
				defer procGlobalUnlock.Call(h)
				size, _, _ := procGlobalSize.Call(h)
				if size > 0 {
					raw := unsafe.Slice((*byte)(unsafe.Pointer(p)), int(size))
					return clipboardContent{Text: decodeUTF16(raw)}, nil
				}
			}
		}
	}
	return clipboardContent{}, nil
}

func readHDrop(h uintptr) []string {
	count, _, _ := procDragQueryFileW.Call(h, 0xFFFFFFFF, 0, 0)
	n := int(count)
	if n <= 0 || n > 100000 {
		return nil
	}
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		length, _, _ := procDragQueryFileW.Call(h, uintptr(i), 0, 0)
		if length == 0 {
			continue
		}
		buf := make([]uint16, length+1)
		procDragQueryFileW.Call(h, uintptr(i), uintptr(unsafe.Pointer(&buf[0])), length+1)
		out = append(out, syscall.UTF16ToString(buf))
	}
	return out
}

func globalAllocBytes(b []byte) (uintptr, error) {
	h, _, _ := procGlobalAlloc.Call(gmemMoveable, uintptr(len(b)))
	if h == 0 {
		return 0, errors.New("GlobalAlloc failed")
	}
	p, _, _ := procGlobalLock.Call(h)
	if p == 0 {
		procGlobalFree.Call(h)
		return 0, errors.New("GlobalLock failed")
	}
	copy(unsafe.Slice((*byte)(unsafe.Pointer(p)), len(b)), b)
	procGlobalUnlock.Call(h)
	return h, nil
}

func utf16Bytes(s string) []byte {
	u := utf16.Encode([]rune(s))
	out := make([]byte, (len(u)+1)*2)
	for i, c := range u {
		binary.LittleEndian.PutUint16(out[i*2:], c)
	}
	return out
}

func decodeUTF16(b []byte) string {
	n := len(b) / 2
	u := make([]uint16, n)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[i*2:])
	}
	for i, c := range u {
		if c == 0 {
			u = u[:i]
			break
		}
	}
	return string(utf16.Decode(u))
}

func setClipboardTextLocked(s string) error {
	procEmptyClipboard.Call()
	h, err := globalAllocBytes(utf16Bytes(s))
	if err != nil {
		return err
	}
	r, _, _ := procSetClipboardData.Call(cfUnicodeText, h)
	if r == 0 {
		procGlobalFree.Call(h)
		return errors.New("SetClipboardData(CF_UNICODETEXT) failed")
	}
	return nil
}

var (
	dropEffectFormatOnce sync.Once
	dropEffectFormat     uintptr
)

// preferredDropEffectFormat returns the clipboard format id for
// "Preferred DropEffect", which tells Explorer that the file list is a copy
// (DROPEFFECT_COPY) rather than a cut/move.
func preferredDropEffectFormat() uintptr {
	dropEffectFormatOnce.Do(func() {
		name, _ := syscall.UTF16PtrFromString("Preferred DropEffect")
		r, _, _ := procRegisterClipboardFormatW.Call(uintptr(unsafe.Pointer(name)))
		dropEffectFormat = r
	})
	return dropEffectFormat
}

func setClipboardFilesLocked(paths []string) error {
	if len(paths) == 0 {
		return errors.New("no files")
	}
	procEmptyClipboard.Call()

	// DROPFILES header (20 bytes): pFiles=20, pt={0,0}, fNC=0, fWide=1,
	// followed by a double-NUL-terminated UTF-16 path list.
	buf := make([]byte, 20, 20+len(paths)*64)
	binary.LittleEndian.PutUint32(buf[0:], 20)
	binary.LittleEndian.PutUint32(buf[16:], 1)
	for _, p := range paths {
		u := utf16.Encode([]rune(p))
		for _, c := range u {
			buf = append(buf, byte(c), byte(c>>8))
		}
		buf = append(buf, 0, 0)
	}
	buf = append(buf, 0, 0)

	h, err := globalAllocBytes(buf)
	if err != nil {
		return err
	}
	r, _, _ := procSetClipboardData.Call(cfHDrop, h)
	if r == 0 {
		procGlobalFree.Call(h)
		return errors.New("SetClipboardData(CF_HDROP) failed")
	}

	// Best effort: mark the drop list as a copy operation.
	if f := preferredDropEffectFormat(); f != 0 {
		effect := []byte{1, 0, 0, 0} // DROPEFFECT_COPY
		if h2, err := globalAllocBytes(effect); err == nil {
			if r2, _, _ := procSetClipboardData.Call(f, h2); r2 == 0 {
				procGlobalFree.Call(h2)
			}
		}
	}
	return nil
}

func (c clipboardContent) preview() string {
	if len(c.Files) > 0 {
		if len(c.Files) == 1 {
			return c.Files[0]
		}
		return fmt.Sprintf("%s 等 %d 项", baseName(c.Files[0]), len(c.Files))
	}
	r := []rune(strings.TrimSpace(c.Text))
	if len(r) > 80 {
		return string(r[:80]) + "…"
	}
	return string(r)
}
