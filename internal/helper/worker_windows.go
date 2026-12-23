//go:build windows

package helper

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	pipeAccessInbound       = 0x00000001
	pipeTypeByte            = 0x00000000
	pipeReadmodeByte        = 0x00000000
	pipeWait                = 0x00000000
	pipeRejectRemoteClients = 0x00000008
	pipeUnlimitedInstances  = 255
	pipeInBufferSize        = 64 << 10
	errnoPipeConnected      = 535 // ERROR_PIPE_CONNECTED
	errnoNoData             = 232 // ERROR_NO_DATA

	// pipeSDDL 允许 SYSTEM / Administrators / 已认证用户连接本机命名管道。
	// 注意：同一登录用户下的普通进程也能连接该管道，这是让用户态 GUI 能调用
	// SYSTEM 助手所必须的；管道拒绝远程客户端（PIPE_REJECT_REMOTE_CLIENTS）。
	pipeSDDL = "D:(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;AU)"
)

// WorkerMain is the entry point of the SYSTEM worker process (--helper-worker).
// The service spawns it in the active console session with the winlogon SYSTEM
// token; it reads input frames from the named pipe and injects them.
func WorkerMain() error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	logf("worker 启动 pid=%d tid=%d", os.Getpid(), windows.GetCurrentThreadId())
	di, err := newDesktopInjector()
	if err != nil {
		logf("worker 初始化失败: %v", err)
		return err
	}
	defer di.close()

	frames := make(chan []byte, 8192)
	go servePipe(PipeName, func(frame []byte) { frames <- frame })
	for frame := range frames {
		di.inject(frame)
	}
	return nil
}

// SecureWorkerMain is the entry point of the worker process created by the
// service directly on the Winlogon secure desktop (--helper-worker-secure).
// Its main thread is attached to the Winlogon desktop from process creation,
// so SendInput injects into the active UAC prompt / lock screen directly.
func SecureWorkerMain() error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	logf("secure worker 启动 pid=%d tid=%d", os.Getpid(), windows.GetCurrentThreadId())
	frames := make(chan []byte, 8192)
	go servePipe(SecurePipeName, func(frame []byte) { frames <- frame })
	for frame := range frames {
		sendFrame(frame)
	}
	return nil
}

// servePipe accepts pipe clients (multiple concurrently) and passes each
// complete input frame to emit. It only returns if a connection fails.
func servePipe(name string, emit func(frame []byte)) {
	sa := newPipeSecurity()
	for {
		h, err := acceptPipeClient(name, sa)
		if err != nil {
			logf("等待管道连接失败: %v", err)
			time.Sleep(500 * time.Millisecond)
			continue
		}
		go func(h windows.Handle) {
			logf("GUI 客户端已连接")
			servePipeConn(h, emit)
			procDisconnectNamedPipe.Call(uintptr(h))
			_ = windows.CloseHandle(h)
			logf("GUI 客户端已断开")
		}(h)
	}
}

func newPipeSecurity() *windows.SecurityAttributes {
	sd, err := windows.SecurityDescriptorFromString(pipeSDDL)
	if err != nil {
		logf("构造管道安全描述符失败: %v", err)
		return nil
	}
	return &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}
}

func acceptPipeClient(name string, sa *windows.SecurityAttributes) (windows.Handle, error) {
	namep, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	var sap uintptr
	if sa != nil {
		sap = uintptr(unsafe.Pointer(sa))
	}
	r, _, e := procCreateNamedPipeW.Call(
		uintptr(unsafe.Pointer(namep)),
		pipeAccessInbound,
		pipeTypeByte|pipeReadmodeByte|pipeWait|pipeRejectRemoteClients,
		pipeUnlimitedInstances,
		0,
		pipeInBufferSize,
		0,
		sap,
	)
	if r == 0 || windows.Handle(r) == windows.InvalidHandle {
		return 0, fmt.Errorf("CreateNamedPipe: %v", e)
	}
	h := windows.Handle(r)

	// ConnectNamedPipe 阻塞直到有客户端连接。
	cr, _, ce := procConnectNamedPipe.Call(uintptr(h), 0)
	if cr == 0 {
		if errno, ok := ce.(syscall.Errno); !ok || (errno != errnoPipeConnected && errno != errnoNoData) {
			_ = windows.CloseHandle(h)
			return 0, fmt.Errorf("ConnectNamedPipe: %v", ce)
		}
	}
	return h, nil
}

func readFullPipe(h windows.Handle, buf []byte) error {
	for len(buf) > 0 {
		var n uint32
		if err := windows.ReadFile(h, buf, &n, nil); err != nil {
			return err
		}
		if n == 0 {
			return io.ErrUnexpectedEOF
		}
		buf = buf[n:]
	}
	return nil
}

func servePipeConn(h windows.Handle, emit func(frame []byte)) {
	var kind [1]byte
	for {
		if err := readFullPipe(h, kind[:]); err != nil {
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				logf("读取管道帧头结束: %v", err)
			}
			return
		}
		plen := payloadLen(kind[0])
		if plen < 0 {
			logf("未知输入帧类型 %d，断开连接", kind[0])
			return
		}
		frame := make([]byte, 1+plen)
		frame[0] = kind[0]
		if plen > 0 {
			if err := readFullPipe(h, frame[1:]); err != nil {
				return
			}
		}
		emit(frame)
	}
}
