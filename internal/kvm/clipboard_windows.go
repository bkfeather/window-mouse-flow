//go:build windows

package kvm

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/png"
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
	cfDIB         = 8
	cfUnicodeText = 13
	cfHDrop       = 15
	cfDIBV5       = 17
	gmemMoveable  = 0x0002

	// 单张剪贴板图片允许的最大字节数（需为协议帧头留出空间）。
	maxClipboardImageBytes = MaxFrameSize - 16
)

// clipboardImage is a raw image clipboard payload. Format is one of "png",
// "dib" (CF_DIB) or "dibv5" (CF_DIBV5).
type clipboardImage struct {
	Format string
	Data   []byte
}

// clipboardContent is what we read from the Windows clipboard. At most one of
// the fields is set.
type clipboardContent struct {
	Files []string
	Text  string
	Image *clipboardImage
}

// empty reports whether the clipboard held no content we support.
func (c clipboardContent) empty() bool {
	return len(c.Files) == 0 && c.Text == "" && (c.Image == nil || len(c.Image.Data) == 0)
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

// SetImage replaces the clipboard with an image (PNG / CF_DIB / CF_DIBV5).
// The change is not reported to onChange. PNG is decoded to CF_DIB before the
// clipboard is opened, so the clipboard is not held open during CPU work.
func (w *ClipboardWatcher) SetImage(img clipboardImage) error {
	var dib []byte
	if img.Format == "png" {
		if d, err := pngToDIB(img.Data); err == nil {
			dib = d
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := openClipboard(); err != nil {
		return err
	}
	err := setClipboardImagePreparedLocked(img, dib)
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
// Priority: file list (CF_HDROP) > non-empty text (CF_UNICODETEXT) > image
// (registered "PNG" > CF_DIB > CF_DIBV5).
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
					if text := decodeUTF16(raw); text != "" {
						return clipboardContent{Text: text}, nil
					}
				}
			}
		}
	}
	if img, ok := readClipboardImageLocked(); ok {
		return clipboardContent{Image: img}, nil
	}
	return clipboardContent{}, nil
}

var (
	pngFormatOnce     sync.Once
	pngFormat         uintptr
	mimePNGFormatOnce sync.Once
	mimePNGFormat     uintptr
)

// pngClipboardFormat returns the registered "PNG" clipboard format id used by
// Snipaste and other screenshot / image tools.
func pngClipboardFormat() uintptr {
	pngFormatOnce.Do(func() {
		pngFormat = registerClipboardFormat("PNG")
	})
	return pngFormat
}

// mimePNGClipboardFormat returns the registered "image/png" format id used by
// Chromium-based apps (WeCom, browsers) to expose raw PNG clipboard images.
func mimePNGClipboardFormat() uintptr {
	mimePNGFormatOnce.Do(func() {
		mimePNGFormat = registerClipboardFormat("image/png")
	})
	return mimePNGFormat
}

func registerClipboardFormat(name string) uintptr {
	p, _ := syscall.UTF16PtrFromString(name)
	r, _, _ := procRegisterClipboardFormatW.Call(uintptr(unsafe.Pointer(p)))
	return r
}

func isPNGData(b []byte) bool {
	return len(b) > 8 && b[0] == 0x89 && b[1] == 0x50 && b[2] == 0x4E && b[3] == 0x47 &&
		b[4] == 0x0D && b[5] == 0x0A && b[6] == 0x1A && b[7] == 0x0A
}

func isValidDIBData(b []byte) bool {
	if len(b) < 40 {
		return false
	}
	sz := binary.LittleEndian.Uint32(b[0:4])
	if sz < 40 || int(sz) > len(b) {
		return false
	}
	w := int32(binary.LittleEndian.Uint32(b[4:8]))
	h := int32(binary.LittleEndian.Uint32(b[8:12]))
	return w > 0 && h != 0
}

// clipboardFormatBytesLocked copies the raw bytes of one clipboard format
// stored in an HGLOBAL.
func clipboardFormatBytesLocked(format uintptr) ([]byte, bool) {
	h, _, _ := procGetClipboardData.Call(format)
	if h == 0 {
		return nil, false
	}
	p, _, _ := procGlobalLock.Call(h)
	if p == 0 {
		return nil, false
	}
	defer procGlobalUnlock.Call(h)
	size, _, _ := procGlobalSize.Call(h)
	if size == 0 || size > uintptr(maxClipboardImageBytes) {
		return nil, false
	}
	out := make([]byte, int(size))
	copy(out, unsafe.Slice((*byte)(unsafe.Pointer(p)), int(size)))
	return out, true
}

func readClipboardImageLocked() (*clipboardImage, bool) {
	if ok, _, _ := procIsClipboardFormatAvailable.Call(cfHDrop); ok != 0 {
		// File lists win over image formats (Explorer also offers thumbnails).
		return nil, false
	}
	for _, f := range []uintptr{mimePNGClipboardFormat(), pngClipboardFormat()} {
		if f == 0 {
			continue
		}
		if ok, _, _ := procIsClipboardFormatAvailable.Call(f); ok != 0 {
			if data, ok := clipboardFormatBytesLocked(f); ok && isPNGData(data) {
				return &clipboardImage{Format: "png", Data: data}, true
			}
		}
	}
	if ok, _, _ := procIsClipboardFormatAvailable.Call(cfDIB); ok != 0 {
		if data, ok := clipboardFormatBytesLocked(cfDIB); ok && isValidDIBData(data) {
			return &clipboardImage{Format: "dib", Data: data}, true
		}
	}
	if ok, _, _ := procIsClipboardFormatAvailable.Call(cfDIBV5); ok != 0 {
		if data, ok := clipboardFormatBytesLocked(cfDIBV5); ok && isValidDIBData(data) {
			return &clipboardImage{Format: "dibv5", Data: data}, true
		}
	}
	return nil, false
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

// setClipboardBytesLocked places raw bytes into one clipboard format. The
// clipboard must already be empty and open.
func setClipboardBytesLocked(format uintptr, data []byte) error {
	h, err := globalAllocBytes(data)
	if err != nil {
		return err
	}
	r, _, _ := procSetClipboardData.Call(format, h)
	if r == 0 {
		procGlobalFree.Call(h)
		return errors.New("SetClipboardData failed")
	}
	return nil
}

// pngToDIB decodes a PNG into a 32-bit bottom-up CF_DIB (BITMAPINFOHEADER +
// BGRA pixels) so that applications which only understand CF_DIB can paste the
// received image.
func pngToDIB(pngData []byte) ([]byte, error) {
	src, err := png.Decode(bytes.NewReader(pngData))
	if err != nil {
		return nil, err
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 || w > 20000 || h > 20000 {
		return nil, errors.New("image dimensions out of range")
	}
	size := int64(w) * int64(h) * 4
	if size <= 0 || size > maxClipboardImageBytes {
		return nil, errors.New("image too large")
	}
	nrgba := image.NewNRGBA(image.Rect(0, 0, w, h))
	draw.Draw(nrgba, nrgba.Bounds(), src, b.Min, draw.Src)

	out := make([]byte, 40+int(size))
	binary.LittleEndian.PutUint32(out[0:], 40)
	binary.LittleEndian.PutUint32(out[4:], uint32(int32(w)))
	binary.LittleEndian.PutUint32(out[8:], uint32(int32(h)))
	binary.LittleEndian.PutUint16(out[12:], 1)
	binary.LittleEndian.PutUint16(out[14:], 32)
	binary.LittleEndian.PutUint32(out[16:], 0) // BI_RGB
	binary.LittleEndian.PutUint32(out[20:], uint32(size))
	for y := 0; y < h; y++ {
		srcRow := nrgba.Pix[(h-1-y)*nrgba.Stride:]
		dstRow := out[40+y*w*4:]
		for x := 0; x < w; x++ {
			dstRow[x*4+0] = srcRow[x*4+2]
			dstRow[x*4+1] = srcRow[x*4+1]
			dstRow[x*4+2] = srcRow[x*4+0]
			dstRow[x*4+3] = srcRow[x*4+3]
		}
	}
	return out, nil
}

// setClipboardImageLocked replaces the clipboard with an image. The clipboard
// must be open.
func setClipboardImageLocked(img clipboardImage) error {
	var dib []byte
	if img.Format == "png" {
		if d, err := pngToDIB(img.Data); err == nil {
			dib = d
		}
	}
	return setClipboardImagePreparedLocked(img, dib)
}

// setClipboardImagePreparedLocked writes an image whose PNG->DIB conversion
// (dib) was already prepared. The clipboard must be open.
func setClipboardImagePreparedLocked(img clipboardImage, dib []byte) error {
	if len(img.Data) == 0 {
		return errors.New("empty image")
	}
	switch img.Format {
	case "png":
		procEmptyClipboard.Call()
		wrote := false
		// 同时写入旧式 "PNG" 与 MIME 风格 "image/png"，兼容 Snipaste、企微、浏览器等。
		for _, f := range []uintptr{pngClipboardFormat(), mimePNGClipboardFormat()} {
			if f == 0 {
				continue
			}
			if err := setClipboardBytesLocked(f, img.Data); err == nil {
				wrote = true
			}
		}
		if len(dib) > 0 {
			if err := setClipboardBytesLocked(cfDIB, dib); err == nil {
				wrote = true
			}
		}
		if !wrote {
			return errors.New("SetClipboardData(PNG/CF_DIB) failed")
		}
		return nil
	case "dib":
		procEmptyClipboard.Call()
		return setClipboardBytesLocked(cfDIB, img.Data)
	case "dibv5":
		procEmptyClipboard.Call()
		if err := setClipboardBytesLocked(cfDIBV5, img.Data); err != nil {
			return err
		}
		// 同时尽量提供 CF_DIB，兼容只请求 CF_DIB 的程序（V5 头以 BITMAPINFOHEADER 开头）。
		_ = setClipboardBytesLocked(cfDIB, img.Data)
		return nil
	default:
		return fmt.Errorf("unsupported image format %q", img.Format)
	}
}

func (c clipboardContent) preview() string {
	if len(c.Files) > 0 {
		if len(c.Files) == 1 {
			return c.Files[0]
		}
		return fmt.Sprintf("%s 等 %d 项", baseName(c.Files[0]), len(c.Files))
	}
	if c.Image != nil && len(c.Image.Data) > 0 {
		return fmt.Sprintf("图片 %s · %s", strings.ToUpper(c.Image.Format), humanBytes(int64(len(c.Image.Data))))
	}
	r := []rune(strings.TrimSpace(c.Text))
	if len(r) > 80 {
		return string(r[:80]) + "…"
	}
	return string(r)
}
