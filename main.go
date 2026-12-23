package main

import (
	"embed"
	"log"
	"os"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"changeme/internal/kvm"
)

// Wails uses Go's `embed` package to embed the frontend files into the binary.
// Any files in the frontend/dist folder will be embedded into the binary and
// made available to the frontend.
// See https://pkg.go.dev/embed for more information.

//go:embed all:frontend/dist
var assets embed.FS

//go:embed build/appicon.png
var trayIcon []byte

func init() {
	// Register event types so the bindings generator knows about them.
	application.RegisterEvent[kvm.Status]("flow:status")
	application.RegisterEvent[kvm.LogEvent]("flow:log")
	application.RegisterEvent[kvm.ClipboardEvent]("flow:clipboard")
	application.RegisterEvent[kvm.TransferEvent]("flow:transfer")
	application.RegisterEvent[AppConfig]("flow:config")
}

func main() {
	// 权限助手相关模式（服务 / worker / 安装卸载）不启动 Wails 界面。
	if handleHelperArgs(os.Args[1:]) {
		return
	}

	svc := NewFlowService()

	app := application.New(application.Options{
		Name:        "WindowMouseFlow",
		Description: "键鼠共享、剪贴板同步与文件互传工具",
		Services: []application.Service{
			application.NewService(svc),
		},
		Assets: application.AssetOptions{
			Handler: application.AssetFileServerFS(assets),
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: false,
		},
	})

	// 先加载本地配置数据库，托盘菜单里的「开机自启动」勾选状态与之保持一致。
	svc.prepare()

	// 参考 go-app-daemon：主窗口默认隐藏，程序运行后驻留在系统托盘。
	win := app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title:            "WindowMouseFlow · 键鼠 / 剪贴板 / 文件共享",
		Width:            1120,
		Height:           720,
		MinWidth:         900,
		MinHeight:        600,
		BackgroundColour: application.NewRGB(8, 10, 18),
		URL:              "/",
		Hidden:           true,
		Windows: application.WindowsWindow{
			Theme: application.Dark,
		},
	})

	showMainWindow := func() {
		if win.IsMinimised() {
			win.Restore()
		}
		if !win.IsVisible() {
			win.Show()
		}
		win.Center()
		win.Focus()
	}

	// 点击关闭按钮只隐藏到托盘，不退出程序；真正退出请用托盘菜单「退出」。
	win.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		e.Cancel()
		win.Hide()
	})

	// 系统托盘：左键点击显示/隐藏主界面，右键弹出菜单。
	tray := app.SystemTray.New()
	tray.SetIcon(trayIcon)
	tray.SetTooltip("WindowMouseFlow · 键鼠 / 剪贴板 / 文件共享")
	tray.OnClick(func() {
		if win.IsVisible() && !win.IsMinimised() {
			win.Hide()
			return
		}
		showMainWindow()
	})

	menu := application.NewMenu()
	menu.Add("打开主界面").OnClick(func(_ *application.Context) {
		showMainWindow()
	})
	autoItem := menu.AddCheckbox("开机自启动", svc.GetConfig().AutoStart)
	autoItem.OnClick(func(ctx *application.Context) {
		if _, err := svc.SetAutoStart(ctx.IsChecked()); err != nil {
			log.Printf("设置开机自启动失败: %v", err)
			// 回滚托盘勾选状态，使其与保存的配置一致。
			checked := svc.GetConfig().AutoStart
			application.InvokeSync(func() { autoItem.SetChecked(checked) })
		}
	})
	menu.AddSeparator()
	menu.Add("退出").OnClick(func(_ *application.Context) {
		app.Quit()
	})
	tray.SetMenu(menu)

	// 在界面里切换「开机自启动」或自动连接保存配置后，同步托盘菜单的勾选状态。
	svc.setConfigListener(func(cfg AppConfig) {
		application.InvokeSync(func() { autoItem.SetChecked(cfg.AutoStart) })
	})

	// 文件传输进度弹窗：每次跨桌面复制 / 传输文件时自动弹出（默认隐藏）。
	svc.setTransferPopup(newTransferPopup(app))

	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}
