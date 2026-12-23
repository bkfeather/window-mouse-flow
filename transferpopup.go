package main

import (
	"sync"
	"syscall"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"changeme/internal/kvm"
)

const (
	transferPopupWidth  = 420
	transferPopupHeight = 176
)

var (
	popupUser32             = syscall.NewLazyDLL("user32.dll")
	procGetForegroundWindow = popupUser32.NewProc("GetForegroundWindow")
	procSetForegroundWindow = popupUser32.NewProc("SetForegroundWindow")
)

func popupForegroundWindow() uintptr {
	r, _, _ := procGetForegroundWindow.Call()
	return r
}

func popupSetForegroundWindow(h uintptr) {
	if h != 0 {
		procSetForegroundWindow.Call(h)
	}
}

// transferPopup 是一个置顶的小弹窗：每次跨桌面复制 / 传输文件时弹出，
// 用进度条展示当前复制文件的信息；完成后自动隐藏。
type transferPopup struct {
	app *application.App
	win *application.WebviewWindow

	mu    sync.Mutex
	timer *time.Timer
}

func newTransferPopup(app *application.App) *transferPopup {
	win := app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:             "transfer-popup",
		Title:            "文件传输",
		Width:            transferPopupWidth,
		Height:           transferPopupHeight,
		MinWidth:         transferPopupWidth,
		MaxWidth:         transferPopupWidth,
		MinHeight:        transferPopupHeight,
		MaxHeight:        transferPopupHeight,
		DisableResize:    true,
		AlwaysOnTop:      true,
		Hidden:           true,
		BackgroundColour: application.NewRGB(12, 15, 26),
		URL:              "/?view=transfer-popup",
		Windows: application.WindowsWindow{
			HiddenOnTaskbar: true,
			Theme:           application.Dark,
		},
	})
	tp := &transferPopup{app: app, win: win}
	// 弹窗上的关闭按钮 / 系统关闭只隐藏，下次复制时复用。
	win.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		e.Cancel()
		tp.Hide()
	})
	return tp
}

// onTransfer reacts to transfer events: show the popup for every copy /
// transfer and (re)arm the auto-hide timer according to the state.
func (tp *transferPopup) onTransfer(ev kvm.TransferEvent) {
	switch ev.State {
	case "cancelled":
		tp.Hide()
	case "pending":
		tp.Show(4 * time.Second)
	case "start", "progress":
		tp.Show(15 * time.Second) // 每次进度事件都会续期
	case "done":
		tp.Show(4 * time.Second)
	case "error":
		tp.Show(8 * time.Second)
	}
}

// Show makes the popup visible and hides it after the given idle duration
// (when after > 0).
func (tp *transferPopup) Show(after time.Duration) {
	tp.mu.Lock()
	if tp.timer != nil {
		tp.timer.Stop()
		tp.timer = nil
	}
	if after > 0 {
		tp.timer = time.AfterFunc(after, tp.Hide)
	}
	tp.mu.Unlock()

	if tp.win.IsVisible() {
		return
	}
	// 显示到主屏工作区右下角；显示后把前台焦点还给原来的窗口，避免打断
	// 资源管理器里刚按下的粘贴 / 后续输入。
	tp.positionBottomRight()
	prev := popupForegroundWindow()
	tp.win.Show()
	if prev != 0 {
		popupSetForegroundWindow(prev)
	}
}

// Hide hides the popup window and clears the auto-hide timer.
func (tp *transferPopup) Hide() {
	tp.mu.Lock()
	if tp.timer != nil {
		tp.timer.Stop()
		tp.timer = nil
	}
	tp.mu.Unlock()
	if tp.win.IsVisible() {
		tp.win.Hide()
	}
}

func (tp *transferPopup) positionBottomRight() {
	if tp.app.Screen == nil {
		return
	}
	scr := tp.app.Screen.GetPrimary()
	if scr == nil {
		return
	}
	wa := scr.WorkArea
	x := wa.X + wa.Width - transferPopupWidth - 16
	y := wa.Y + wa.Height - transferPopupHeight - 16
	if x < wa.X {
		x = wa.X
	}
	if y < wa.Y {
		y = wa.Y
	}
	tp.win.SetPosition(x, y)
}
