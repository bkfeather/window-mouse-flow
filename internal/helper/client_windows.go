//go:build windows

package helper

import (
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"
)

// Fallback has the same method set as kvm.InputInjector; it is used when the
// helper service is unavailable (or the worker is not running).
type Fallback interface {
	MouseAbs(nx, ny uint16)
	MouseButton(button uint8, down bool)
	MouseWheel(dx, dy int32)
	Key(vk, scan uint16, ext, up bool)
}

// Proxy implements the client input injector by forwarding input frames to
// the SYSTEM helper over a named pipe. When the helper is unreachable, events
// fall back to the in-process SendInput implementation (which still works for
// normal, non-elevated windows on the default desktop).
type Proxy struct {
	pipeName string
	fallback Fallback

	mu        sync.Mutex
	h         windows.Handle
	lastTry   time.Time
	connected atomic.Bool
}

// NewProxy creates a proxy connected to the default helper pipe.
func NewProxy(fallback Fallback) *Proxy {
	return newProxyForPipe(PipeName, fallback)
}

func newProxyForPipe(pipeName string, fallback Fallback) *Proxy {
	return &Proxy{pipeName: pipeName, fallback: fallback}
}

// Connected reports whether the helper pipe is currently connected.
func (p *Proxy) Connected() bool { return p.connected.Load() }

// EnsureConnected tries to open the helper pipe and keeps the handle.
// It is used by the UI to show whether the helper is available.
func (p *Proxy) EnsureConnected() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.h != 0 {
		return true
	}
	h, err := openPipeClient(p.pipeName)
	if err != nil {
		p.connected.Store(false)
		return false
	}
	p.h = h
	p.connected.Store(true)
	return true
}

func openPipeClient(name string) (windows.Handle, error) {
	namep, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	h, err := windows.CreateFile(namep, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return 0, err
	}
	return h, nil
}

// write sends one frame to the helper. It returns false when the helper is
// not available so the caller can use the fallback.
func (p *Proxy) write(frame []byte) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.h == 0 {
		// 限制重连探测频率，避免没装助手时每个输入事件都去打开管道。
		if !p.lastTry.IsZero() && time.Since(p.lastTry) < 2*time.Second {
			return false
		}
		p.lastTry = time.Now()
		h, err := openPipeClient(p.pipeName)
		if err != nil {
			p.connected.Store(false)
			return false
		}
		p.h = h
		p.connected.Store(true)
	}
	var n uint32
	if err := windows.WriteFile(p.h, frame, &n, nil); err != nil || int(n) != len(frame) {
		_ = windows.CloseHandle(p.h)
		p.h = 0
		p.lastTry = time.Now()
		p.connected.Store(false)
		return false
	}
	return true
}

// MouseAbs implements the input injector interface.
func (p *Proxy) MouseAbs(nx, ny uint16) {
	if p.write(frameMouseAbs(nx, ny)) {
		return
	}
	if p.fallback != nil {
		p.fallback.MouseAbs(nx, ny)
	}
}

// MouseButton implements the input injector interface.
func (p *Proxy) MouseButton(button uint8, down bool) {
	if p.write(frameMouseButton(button, down)) {
		return
	}
	if p.fallback != nil {
		p.fallback.MouseButton(button, down)
	}
}

// MouseWheel implements the input injector interface.
func (p *Proxy) MouseWheel(dx, dy int32) {
	if p.write(frameMouseWheel(dx, dy)) {
		return
	}
	if p.fallback != nil {
		p.fallback.MouseWheel(dx, dy)
	}
}

// Key implements the input injector interface.
func (p *Proxy) Key(vk, scan uint16, ext, up bool) {
	if p.write(frameKey(vk, scan, ext, up)) {
		return
	}
	if p.fallback != nil {
		p.fallback.Key(vk, scan, ext, up)
	}
}
