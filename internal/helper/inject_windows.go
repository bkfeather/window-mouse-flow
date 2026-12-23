//go:build windows

package helper

import (
	"encoding/binary"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modUser32   = syscall.NewLazyDLL("user32.dll")
	modKernel32 = syscall.NewLazyDLL("kernel32.dll")
	modShell32  = syscall.NewLazyDLL("shell32.dll")

	procSendInput          = modUser32.NewProc("SendInput")
	procOpenInputDesktop   = modUser32.NewProc("OpenInputDesktop")
	procGetUserObjectInfoW = modUser32.NewProc("GetUserObjectInformationW")
	procCloseDesktop       = modUser32.NewProc("CloseDesktop")
	procMessageBoxW        = modUser32.NewProc("MessageBoxW")
	// ShellExecuteW 由 shell32.dll 导出（user32.dll 没有该导出，误绑定会在调用时 panic 导致进程直接退出）。
	procShellExecuteW = modShell32.NewProc("ShellExecuteW")

	procWTSGetActiveConsoleSessionId = modKernel32.NewProc("WTSGetActiveConsoleSessionId")
	procCreateNamedPipeW             = modKernel32.NewProc("CreateNamedPipeW")
	procConnectNamedPipe             = modKernel32.NewProc("ConnectNamedPipe")
	procDisconnectNamedPipe          = modKernel32.NewProc("DisconnectNamedPipe")
)

const (
	inputMouse    = 0
	inputKeyboard = 1

	mouseeventfMove       = 0x0001
	mouseeventfLeftDown   = 0x0002
	mouseeventfLeftUp     = 0x0004
	mouseeventfRightDown  = 0x0008
	mouseeventfRightUp    = 0x0010
	mouseeventfMiddleDown = 0x0020
	mouseeventfMiddleUp   = 0x0040
	mouseeventfXDown      = 0x0080
	mouseeventfXUp        = 0x0100
	mouseeventfWheel      = 0x0800
	mouseeventfHWheel     = 0x1000
	mouseeventfAbsolute   = 0x8000

	keyeventfExtendedKey = 0x0001
	keyeventfKeyUp       = 0x0002

	desktopReadObjects = 0x0001
	uoiName            = 2

	// SecurePipeName is the named pipe to the worker process that lives on the
	// Winlogon secure desktop (used while the UAC prompt / lock screen is active).
	SecurePipeName = `\\.\pipe\windowmouseflow-helper-secure`

	// extraInfoForwarded 必须与 internal/kvm 的 extraInfoForwarded 保持一致：
	// 被控端 GUI 的低级键盘钩子依靠该 dwExtraInfo 标记把助手注入的按键识别为
	// 「主控端转发的用户输入」；若丢失该标记，转发来的 Ctrl+V 不会被粘贴拦截，
	// 导致跨机复制的文件无法粘贴（普通文字粘贴不受影响，所以容易漏掉）。
	extraInfoForwarded = 0x4B564D01
)

type mouseInput struct {
	dx          int32
	dy          int32
	mouseData   uint32
	dwFlags     uint32
	time        uint32
	dwExtraInfo uintptr
}

type keybdInput struct {
	wVk         uint16
	wScan       uint16
	dwFlags     uint32
	time        uint32
	dwExtraInfo uintptr
}

type winInput struct {
	typ  uint32
	_    uint32
	data [32]byte
}

func init() {
	if unsafe.Sizeof(winInput{}) != 40 || unsafe.Sizeof(mouseInput{}) != 32 || unsafe.Sizeof(keybdInput{}) != 24 {
		panic("unexpected INPUT structure layout")
	}
}

func sendWinInput(in *winInput) uint32 {
	r, _, _ := procSendInput.Call(1, uintptr(unsafe.Pointer(in)), unsafe.Sizeof(*in))
	return uint32(r)
}

func mouseInputOf(mi mouseInput) uint32 {
	in := winInput{typ: inputMouse}
	*(*mouseInput)(unsafe.Pointer(&in.data[0])) = mi
	return sendWinInput(&in)
}

func keyInputOf(vk, scan uint16, ext, up bool) uint32 {
	var flags uint32
	if ext {
		flags |= keyeventfExtendedKey
	}
	if up {
		flags |= keyeventfKeyUp
	}
	in := winInput{typ: inputKeyboard}
	*(*keybdInput)(unsafe.Pointer(&in.data[0])) = keybdInput{
		wVk:         vk,
		wScan:       scan,
		dwFlags:     flags,
		dwExtraInfo: extraInfoForwarded,
	}
	return sendWinInput(&in)
}

// sendFrame injects one input frame using SendInput on the calling thread's
// desktop. It returns the number of events injected (0 on failure).
func sendFrame(frame []byte) uint32 {
	if len(frame) == 0 {
		return 0
	}
	switch frame[0] {
	case KindMouseAbs:
		if len(frame) < 5 {
			return 0
		}
		nx := binary.LittleEndian.Uint16(frame[1:])
		ny := binary.LittleEndian.Uint16(frame[3:])
		return mouseInputOf(mouseInput{
			dx:      int32(nx),
			dy:      int32(ny),
			dwFlags: mouseeventfMove | mouseeventfAbsolute,
		})
	case KindMouseButton:
		if len(frame) < 3 {
			return 0
		}
		down := frame[2] != 0
		var flags, data uint32
		switch frame[1] {
		case 1:
			if down {
				flags = mouseeventfLeftDown
			} else {
				flags = mouseeventfLeftUp
			}
		case 2:
			if down {
				flags = mouseeventfRightDown
			} else {
				flags = mouseeventfRightUp
			}
		case 3:
			if down {
				flags = mouseeventfMiddleDown
			} else {
				flags = mouseeventfMiddleUp
			}
		case 4, 5:
			if down {
				flags = mouseeventfXDown
			} else {
				flags = mouseeventfXUp
			}
			if frame[1] == 5 {
				data = 2 << 16
			} else {
				data = 1 << 16
			}
		default:
			return 0
		}
		return mouseInputOf(mouseInput{mouseData: data, dwFlags: flags})
	case KindMouseWheel:
		if len(frame) < 9 {
			return 0
		}
		dx := int32(binary.LittleEndian.Uint32(frame[1:]))
		dy := int32(binary.LittleEndian.Uint32(frame[5:]))
		var res uint32
		if dy != 0 {
			res += mouseInputOf(mouseInput{mouseData: uint32(dy), dwFlags: mouseeventfWheel})
		}
		if dx != 0 {
			res += mouseInputOf(mouseInput{mouseData: uint32(dx), dwFlags: mouseeventfHWheel})
		}
		if dx == 0 && dy == 0 {
			return 1
		}
		return res
	case KindKey:
		if len(frame) < 6 {
			return 0
		}
		vk := binary.LittleEndian.Uint16(frame[1:])
		scan := binary.LittleEndian.Uint16(frame[3:])
		flags := frame[5]
		return keyInputOf(vk, scan, flags&1 != 0, flags&2 != 0)
	}
	return 0
}

// activeInputDesktopName returns the name of the desktop that currently
// receives user input ("Default", "Winlogon", ...), or "" when unknown.
func activeInputDesktopName() string {
	h, _, _ := procOpenInputDesktop.Call(0, 0, desktopReadObjects)
	if h == 0 {
		return ""
	}
	defer procCloseDesktop.Call(h)
	var buf [64]uint16
	var needed uint32
	r, _, _ := procGetUserObjectInfoW.Call(
		h, uoiName,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)*2),
		uintptr(unsafe.Pointer(&needed)),
	)
	if r == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:])
}

// desktopInjector runs in the Default-desktop worker process. It injects
// frames directly while the Default desktop is the active input desktop, and
// forwards frames to the secure worker process (which was created directly on
// the Winlogon desktop by the service) while the UAC prompt / lock screen is
// active.
//
// Note: switching the current thread to the Winlogon desktop with
// SetThreadDesktop fails with ERROR_BUSY (170) on Go runtime threads
// ("The requested resource is in use"), so we never switch desktops in-process.
// A separate process created with lpDesktop = "WinSta0\Winlogon" has its main
// thread attached to the secure desktop from birth (the Deskflow/TigerVNC
// pattern) and can inject there directly.
type desktopInjector struct {
	active    string
	lastCheck time.Time

	secureH  windows.Handle
	lastTry  time.Time
	lastWarn time.Time
}

func newDesktopInjector() (*desktopInjector, error) {
	return &desktopInjector{active: activeInputDesktopName(), lastCheck: time.Now()}, nil
}

func (di *desktopInjector) close() {
	if di.secureH != 0 {
		_ = windows.CloseHandle(di.secureH)
		di.secureH = 0
	}
}

func (di *desktopInjector) refresh(force bool) {
	if !force && time.Since(di.lastCheck) < 120*time.Millisecond {
		return
	}
	di.lastCheck = time.Now()
	name := activeInputDesktopName()
	if name == "" || strings.EqualFold(name, di.active) {
		return
	}
	logf("输入桌面切换: %s -> %s", di.active, name)
	di.active = name
}

func (di *desktopInjector) onSecureDesktop() bool {
	return strings.EqualFold(di.active, "Winlogon")
}

// inject injects one input frame on the currently active input desktop.
func (di *desktopInjector) inject(frame []byte) {
	di.refresh(false)
	if di.onSecureDesktop() {
		di.sendToSecure(frame)
		return
	}
	if sendFrame(frame) != 0 {
		return
	}
	// 可能刚好赶上桌面切换（例如 UAC 刚弹出的瞬间）：强制重新判断再投递一次。
	di.refresh(true)
	if di.onSecureDesktop() {
		di.sendToSecure(frame)
		return
	}
	sendFrame(frame)
}

func (di *desktopInjector) sendToSecure(frame []byte) {
	h := di.secureHandle()
	if h == 0 {
		return
	}
	var n uint32
	if err := windows.WriteFile(h, frame, &n, nil); err != nil || int(n) != len(frame) {
		_ = windows.CloseHandle(h)
		di.secureH = 0
		di.lastTry = time.Now()
		if time.Since(di.lastWarn) > 5*time.Second {
			logf("转发到安全桌面 worker 失败: %v", err)
			di.lastWarn = time.Now()
		}
	}
}

func (di *desktopInjector) secureHandle() windows.Handle {
	if di.secureH != 0 {
		return di.secureH
	}
	if !di.lastTry.IsZero() && time.Since(di.lastTry) < 2*time.Second {
		return 0
	}
	di.lastTry = time.Now()
	namep, err := windows.UTF16PtrFromString(SecurePipeName)
	if err != nil {
		return 0
	}
	h, err := windows.CreateFile(namep, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		if time.Since(di.lastWarn) > 10*time.Second {
			logf("连接安全桌面 worker 管道失败: %v", err)
			di.lastWarn = time.Now()
		}
		return 0
	}
	di.secureH = h
	return h
}
