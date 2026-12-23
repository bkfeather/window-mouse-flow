package kvm

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Roles / sides.
const (
	RoleServer = "server"
	RoleClient = "client"

	SideRight = "right" // the client screen is to the right of the server's cursor edge
	SideLeft  = "left"  // the client screen is to the left
)

// Connection states reported in Status.State.
const (
	StateStopped    = "stopped"
	StateListening  = "listening"
	StateConnecting = "connecting"
	StateConnected  = "connected"
	StateError      = "error"
)

// Config configures a server or a client endpoint.
type Config struct {
	Role       string
	Name       string // display name sent in the handshake
	ListenAddr string // server: e.g. ":24800"
	ServerAddr string // client: e.g. "192.168.1.20:24800"
	Side       string // server: where the client screen sits (SideRight / SideLeft)
}

// Status is the snapshot pushed to the UI.
type Status struct {
	Role         string `json:"role"`
	State        string `json:"state"`
	PeerName     string `json:"peerName"`
	PeerAddr     string `json:"peerAddr"`
	LocalAddr    string `json:"localAddr"`
	ListenAddr   string `json:"listenAddr"`
	ServerAddr   string `json:"serverAddr"`
	Side         string `json:"side"`
	RemoteActive bool   `json:"remoteActive"`
	Message      string `json:"message"`
}

// LogEvent is a log line pushed to the UI.
type LogEvent struct {
	Level   string `json:"level"` // info | warn | error
	Message string `json:"message"`
	Time    string `json:"time"`
}

// ClipboardEvent describes a clipboard change that was sent or received.
type ClipboardEvent struct {
	Direction string `json:"direction"` // send | recv
	Kind      string `json:"kind"`      // text | files | image
	Preview   string `json:"preview"`
	Size      int    `json:"size"` // rune count for text, byte count for image, file count for files
	Time      string `json:"time"`
	// CopiedAt is the source-side copy time (HH:MM:SS) carried with the
	// clipboard handoff, when known; Time is when the handoff happened.
	CopiedAt string `json:"copiedAt,omitempty"`
}

// TransferEvent reports file-transfer progress.
type TransferEvent struct {
	Direction  string `json:"direction"` // send | recv
	Current    string `json:"current"`
	Index      int    `json:"index"` // 1-based
	Count      int    `json:"count"`
	BytesDone  int64  `json:"bytesDone"`
	BytesTotal int64  `json:"bytesTotal"`
	State      string `json:"state"` // start | progress | done | error
	Message    string `json:"message"`
}

// Callbacks receive endpoint events. Any field may be nil.
type Callbacks struct {
	OnStatus    func(Status)
	OnLog       func(level, msg string)
	OnClipboard func(ClipboardEvent)
	OnTransfer  func(TransferEvent)
}

func (c Callbacks) log(level, format string, args ...any) {
	if c.OnLog != nil {
		c.OnLog(level, fmt.Sprintf(format, args...))
	}
}

func (c Callbacks) logf(level, msg string) {
	if c.OnLog != nil {
		c.OnLog(level, msg)
	}
}

func (c Callbacks) clipboard(ev ClipboardEvent) {
	if ev.Time == "" {
		ev.Time = time.Now().Format("15:04:05")
	}
	if c.OnClipboard != nil {
		c.OnClipboard(ev)
	}
}

func (c Callbacks) transfer(ev TransferEvent) {
	if c.OnTransfer != nil {
		c.OnTransfer(ev)
	}
}

// DefaultName returns the local host name, used as the display name.
func DefaultName() string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "windows-pc"
}

// NormalizeAddr adds the default port when addr has none.
func NormalizeAddr(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return addr
	}
	if _, _, err := net.SplitHostPort(addr); err == nil {
		return addr
	}
	return net.JoinHostPort(addr, strconv.Itoa(DefaultPort))
}

// RecvDir is the directory where incoming files are placed before they are
// published on the clipboard.
func RecvDir() string {
	return filepath.Join(os.TempDir(), "WindowMouseFlow", "recv")
}

// LocalIPs returns non-loopback IPv4 addresses of this machine.
func LocalIPs() []string {
	var out []string
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return out
	}
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok || ipnet.IP.IsLoopback() {
			continue
		}
		if v4 := ipnet.IP.To4(); v4 != nil {
			out = append(out, v4.String())
		}
	}
	return out
}

// baseName returns the last path element, handling both slash styles.
func baseName(p string) string {
	return filepath.Base(strings.ReplaceAll(p, "/", string(filepath.Separator)))
}
