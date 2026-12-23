// Package kvm implements a small DeskFlow-style KVM (keyboard/mouse sharing)
// with clipboard text sync and file copy between two Windows machines.
package kvm

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
)

const (
	// ProtocolVersion is bumped whenever the frame format changes.
	// v2: clipboard is synced at screen switches only; added MsgClipboardRequest.
	// v3: added MsgClipboardImage for image clipboard (PNG / CF_DIB / CF_DIBV5).
	ProtocolVersion = 3
	// DefaultPort is the TCP port used unless the user picks another one.
	DefaultPort = 24800
	// MaxFrameSize guards against malformed / hostile frames. It must fit a 4K
	// uncompressed CF_DIB clipboard image (~33 MiB) in a single frame.
	MaxFrameSize = 64 << 20
	// fileChunkSize is the payload size of each MsgFileData frame.
	fileChunkSize = 64 << 10
	// maxClipboardText is the largest text clipboard we are willing to sync.
	maxClipboardText = 2 << 20
	// HotkeyLabel is the hotkey that forces the cursor back from the remote machine.
	HotkeyLabel = "Ctrl+Alt+F12"
)

// MsgType identifies the payload of a frame.
type MsgType byte

const (
	MsgHandshake MsgType = iota + 1
	MsgPing
	MsgPong
	MsgMouseAbs    // [nx uint16][ny uint16] normalized 0..65535
	MsgMouseButton // [button uint8][down uint8]
	MsgMouseWheel  // [dx int32][dy int32] in Windows wheel units
	MsgKey         // [vk uint16][scan uint16][flags uint8]
	MsgClipboardText
	MsgFilesOffer // JSON FilesOffer
	MsgFileStart  // JSON FileStart
	MsgFileData   // raw bytes belonging to the file started by MsgFileStart
	MsgFileEnd
	MsgFilesDone      // JSON FilesDone
	MsgFilePull       // JSON FilePull: ask the sender to stream an announced batch
	MsgFilesAbort     // JSON FilesAbort: the announced batch cannot be served
	MsgClipboardClear // empty payload: peer clipboard now holds unsupported/empty content
	// MsgClipboardRequest (empty payload, server -> client): the cursor is
	// leaving the client screen, reply with the client's current clipboard
	// (MsgClipboardText / MsgFilesOffer / MsgClipboardImage) so it is copied to
	// the server.
	MsgClipboardRequest
	// MsgClipboardImage: clipboard image. Payload:
	// [format:1][copiedAt:int64 LE millis][image data...], format:
	// 1 = CF_DIB, 2 = CF_DIBV5, 3 = PNG (registered "PNG" format).
	MsgClipboardImage
)

// Handshake is exchanged once after connecting.
type Handshake struct {
	Version int    `json:"version"`
	Name    string `json:"name"`
	Role    string `json:"role"` // "server" (main machine) or "client" (controlled machine)
	ScreenW int    `json:"screenW"`
	ScreenH int    `json:"screenH"`
}

// FileMeta describes one file (path relative to the copied root) in an offer.
type FileMeta struct {
	RelPath string `json:"relPath"`
	Size    int64  `json:"size"`
}

// FilesOffer announces a batch of files that is about to be sent.
type FilesOffer struct {
	ID         uint32     `json:"id"`
	Files      []FileMeta `json:"files"`
	TotalBytes int64      `json:"totalBytes"`
	// CopiedAt is when the files were copied on the source machine (Unix
	// milliseconds, optional). Used for dedupe/display, not for ordering across
	// machines whose clocks may differ.
	CopiedAt int64 `json:"copiedAt,omitempty"`
}

// ClipboardText is the payload of MsgClipboardText.
type ClipboardText struct {
	Text string `json:"text"`
	// CopiedAt is when the text was copied on the source machine (Unix
	// milliseconds, optional).
	CopiedAt int64 `json:"copiedAt,omitempty"`
}

// FileStart announces the start of one file inside a batch.
type FileStart struct {
	ID      uint32 `json:"id"`
	Index   int    `json:"index"`
	RelPath string `json:"relPath"`
	Size    int64  `json:"size"`
}

// FilesDone marks the end of a batch.
type FilesDone struct {
	ID uint32 `json:"id"`
}

// FilePull asks the sender to stream the contents of an announced batch.
// It is sent only when the user pastes on the receiving side.
type FilePull struct {
	ID uint32 `json:"id"`
}

// FilesAbort reports that an announced batch cannot be served (for example
// because the source files were deleted after the copy).
type FilesAbort struct {
	ID     uint32 `json:"id"`
	Reason string `json:"reason"`
}

// Conn is a framed, concurrency-safe connection.
type Conn struct {
	nc  net.Conn
	br  *bufio.Reader
	bw  *bufio.Writer
	wmu sync.Mutex
}

func newConn(nc net.Conn) *Conn {
	return &Conn{
		nc: nc,
		br: bufio.NewReaderSize(nc, 128<<10),
		bw: bufio.NewWriterSize(nc, 128<<10),
	}
}

// WriteFrame writes one frame atomically. Safe for concurrent use.
func (c *Conn) WriteFrame(t MsgType, payload []byte) error {
	if len(payload) > MaxFrameSize {
		return fmt.Errorf("frame too large: %d bytes", len(payload))
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	var hdr [5]byte
	hdr[0] = byte(t)
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(payload)))
	if _, err := c.bw.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := c.bw.Write(payload); err != nil {
			return err
		}
	}
	return c.bw.Flush()
}

// WriteJSON marshals v and writes it as a frame.
func (c *Conn) WriteJSON(t MsgType, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.WriteFrame(t, b)
}

// ReadFrame reads the next frame.
func (c *Conn) ReadFrame() (MsgType, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > MaxFrameSize {
		return 0, nil, fmt.Errorf("frame too large: %d bytes", n)
	}
	var payload []byte
	if n > 0 {
		payload = make([]byte, n)
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return 0, nil, err
		}
	}
	return MsgType(hdr[0]), payload, nil
}

// Close closes the underlying connection.
func (c *Conn) Close() error { return c.nc.Close() }

func encodeMouseAbs(nx, ny uint16) []byte {
	b := make([]byte, 4)
	binary.LittleEndian.PutUint16(b[0:], nx)
	binary.LittleEndian.PutUint16(b[2:], ny)
	return b
}

func decodeMouseAbs(b []byte) (nx, ny uint16, err error) {
	if len(b) < 4 {
		return 0, 0, errors.New("short MsgMouseAbs payload")
	}
	return binary.LittleEndian.Uint16(b[0:]), binary.LittleEndian.Uint16(b[2:]), nil
}

func encodeMouseButton(button uint8, down bool) []byte {
	d := byte(0)
	if down {
		d = 1
	}
	return []byte{button, d}
}

func decodeMouseButton(b []byte) (button uint8, down bool, err error) {
	if len(b) < 2 {
		return 0, false, errors.New("short MsgMouseButton payload")
	}
	return b[0], b[1] != 0, nil
}

func encodeMouseWheel(dx, dy int32) []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint32(b[0:], uint32(dx))
	binary.LittleEndian.PutUint32(b[4:], uint32(dy))
	return b
}

func decodeMouseWheel(b []byte) (dx, dy int32, err error) {
	if len(b) < 8 {
		return 0, 0, errors.New("short MsgMouseWheel payload")
	}
	return int32(binary.LittleEndian.Uint32(b[0:])), int32(binary.LittleEndian.Uint32(b[4:])), nil
}

const (
	keyFlagExtended = 1 << 0
	keyFlagUp       = 1 << 1
)

func encodeKey(vk, scan uint16, ext, up bool) []byte {
	b := make([]byte, 5)
	binary.LittleEndian.PutUint16(b[0:], vk)
	binary.LittleEndian.PutUint16(b[2:], scan)
	var f byte
	if ext {
		f |= keyFlagExtended
	}
	if up {
		f |= keyFlagUp
	}
	b[4] = f
	return b
}

func decodeKey(b []byte) (vk, scan uint16, ext, up bool, err error) {
	if len(b) < 5 {
		return 0, 0, false, false, errors.New("short MsgKey payload")
	}
	vk = binary.LittleEndian.Uint16(b[0:])
	scan = binary.LittleEndian.Uint16(b[2:])
	ext = b[4]&keyFlagExtended != 0
	up = b[4]&keyFlagUp != 0
	return vk, scan, ext, up, nil
}
