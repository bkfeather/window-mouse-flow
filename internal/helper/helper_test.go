//go:build windows

package helper

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestFrames(t *testing.T) {
	cases := []struct {
		name  string
		frame []byte
		kind  byte
		plen  int
	}{
		{"mouseAbs", frameMouseAbs(0x1234, 0xABCD), KindMouseAbs, 4},
		{"mouseButton", frameMouseButton(4, true), KindMouseButton, 2},
		{"mouseWheel", frameMouseWheel(-120, 240), KindMouseWheel, 8},
		{"key", frameKey(0x25, 0x4B, true, true), KindKey, 5},
	}
	for _, c := range cases {
		if c.frame[0] != c.kind {
			t.Errorf("%s: kind = %d, want %d", c.name, c.frame[0], c.kind)
		}
		if got := payloadLen(c.frame[0]); got != c.plen {
			t.Errorf("%s: payloadLen = %d, want %d", c.name, got, c.plen)
		}
		if len(c.frame) != 1+c.plen {
			t.Errorf("%s: frame len = %d, want %d", c.name, len(c.frame), 1+c.plen)
		}
	}
	if payloadLen(99) != -1 {
		t.Error("unknown kind should return -1")
	}
	if b := frameMouseButton(1, false); b[1] != 1 || b[2] != 0 {
		t.Errorf("mouseButton frame = %v", b)
	}
	if k := frameKey(0x41, 0x1E, false, true); k[5] != 2 {
		t.Errorf("key flags = %d, want 2 (up)", k[5])
	}
}

type recordingFallback struct {
	mu     sync.Mutex
	events []string
}

func (r *recordingFallback) add(s string) {
	r.mu.Lock()
	r.events = append(r.events, s)
	r.mu.Unlock()
}
func (r *recordingFallback) MouseAbs(nx, ny uint16) { r.add(fmt.Sprintf("abs:%d,%d", nx, ny)) }
func (r *recordingFallback) MouseButton(button uint8, down bool) {
	r.add(fmt.Sprintf("btn:%d:%v", button, down))
}
func (r *recordingFallback) MouseWheel(dx, dy int32) { r.add(fmt.Sprintf("wheel:%d,%d", dx, dy)) }
func (r *recordingFallback) Key(vk, scan uint16, ext, up bool) {
	r.add(fmt.Sprintf("key:%d,%d:%v:%v", vk, scan, ext, up))
}
func (r *recordingFallback) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.events)
}

func TestProxyFallbackWithoutHelper(t *testing.T) {
	pipe := fmt.Sprintf(`\\.\pipe\windowmouseflow-helper-missing-%d`, os.Getpid())
	fb := &recordingFallback{}
	p := newProxyForPipe(pipe, fb)

	if p.EnsureConnected() {
		t.Fatal("EnsureConnected should fail when no helper is running")
	}
	p.MouseAbs(1, 2)
	p.MouseButton(1, true)
	p.MouseWheel(0, -120)
	p.Key(0x41, 0x1E, false, false)

	if fb.count() != 4 {
		t.Fatalf("fallback should receive all 4 events, got %d (%v)", fb.count(), fb.events)
	}
	if p.Connected() {
		t.Fatal("Connected() should be false without helper")
	}
}

func TestProxyDeliversToPipe(t *testing.T) {
	pipe := fmt.Sprintf(`\\.\pipe\windowmouseflow-helper-test-%d`, os.Getpid())
	got := make(chan []byte, 64)
	go servePipe(pipe, func(frame []byte) {
		cp := append([]byte(nil), frame...)
		got <- cp
	})

	fb := &recordingFallback{}
	p := newProxyForPipe(pipe, fb)

	// Wait until the pipe instance is listening.
	connected := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if p.EnsureConnected() {
			connected = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !connected {
		t.Fatal("could not connect to helper pipe")
	}

	want := [][]byte{
		frameMouseAbs(12345, 54321),
		frameMouseButton(2, true),
		frameMouseButton(2, false),
		frameMouseWheel(0, 120),
		frameKey(0x25, 0x4B, true, true),
	}
	p.MouseAbs(12345, 54321)
	p.MouseButton(2, true)
	p.MouseButton(2, false)
	p.MouseWheel(0, 120)
	p.Key(0x25, 0x4B, true, true)

	for i, w := range want {
		select {
		case g := <-got:
			if !bytes.Equal(g, w) {
				t.Fatalf("frame %d = % x, want % x", i, g, w)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timeout waiting for frame %d", i)
		}
	}
	if fb.count() != 0 {
		t.Fatalf("fallback must not be called while helper is connected, got %v", fb.events)
	}
	if !p.Connected() {
		t.Fatal("Connected() should be true")
	}
}

func TestKeyForwardedMarker(t *testing.T) {
	// 必须与 internal/kvm 的 extraInfoForwarded 一致，否则被控端键盘钩子
	// 无法把助手注入的 Ctrl+V 识别为转发的用户输入，跨机文件粘贴会失效。
	if extraInfoForwarded != 0x4B564D01 {
		t.Fatalf("extraInfoForwarded = %#x, want 0x4B564D01 (must match internal/kvm)", extraInfoForwarded)
	}
}

// TestShellExecuteAvailable 验证 ShellExecuteW 绑定在正确的系统 DLL 上：
// 若误绑定到 user32.dll，提权重启（runas）时会因找不到导出而 panic 退出。
func TestShellExecuteAvailable(t *testing.T) {
	if err := procShellExecuteW.Find(); err != nil {
		t.Fatalf("ShellExecuteW 不可用: %v", err)
	}
}

// TestAdminTaskDefinition 验证计划任务 XML 的关键属性：当前用户 SID、交互令牌、
// 最高权限、按需启动，以及可执行路径的 XML 转义。
func TestAdminTaskDefinition(t *testing.T) {
	if err := procShellExW.Find(); err != nil {
		t.Fatalf("ShellExecuteExW 不可用: %v", err)
	}
	sid, err := CurrentUserSID()
	if err != nil || sid == "" {
		t.Fatalf("CurrentUserSID() = %q, %v", sid, err)
	}
	x := adminTaskXML(`C:\Program Files\A&B\window-mouse-flow.exe`, `C:\Program Files\A&B`, sid)
	for _, want := range []string{
		"<UserId>" + sid + "</UserId>",
		"<LogonType>InteractiveToken</LogonType>",
		"<RunLevel>HighestAvailable</RunLevel>",
		"<AllowStartOnDemand>true</AllowStartOnDemand>",
		`<Command>C:\Program Files\A&amp;B\window-mouse-flow.exe</Command>`,
	} {
		if !strings.Contains(x, want) {
			t.Fatalf("admin task XML missing %q", want)
		}
	}
}
