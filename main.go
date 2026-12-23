package main

import (
	"embed"
	"fmt"
	"log"
	"os"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"changeme/internal/helper"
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

	// 默认管理员方式启动：优先通过已创建的最高权限计划任务无 UAC 启动；
	// 任务不存在/不可用时才通过一次 UAC 提权创建任务并启动。
	// 用户取消 UAC 或任务创建失败时继续以普通权限运行，不退出程序。
	if svc.GetConfig().RunAsAdmin && !helper.IsElevated() {
		started := false
		if err := helper.RunAdminTask(); err == nil {
			started = true
		} else if sid, serr := helper.CurrentUserSID(); serr != nil {
			svc.addLog("warn", "获取当前用户 SID 失败: %v", serr)
		} else if code, err := helper.RunElevatedAndWait("--install-admin-task " + sid); err != nil {
			svc.addLog("warn", "通过管理员任务启动失败: %v", err)
		} else if code != 0 {
			svc.addLog("warn", "安装管理员启动任务失败（退出码 %d）", code)
		} else {
			started = true
		}
		if started {
			svc.stopAll()
			svc.CloseForRelaunch()
			return
		}
		svc.addLog("warn", "默认管理员方式启动未成功，已按普通权限继续运行")
	}
	// 已以管理员身份运行时刷新计划任务路径/配置，确保后续可从普通权限无 UAC 拉起。
	if svc.GetConfig().RunAsAdmin && helper.IsElevated() {
		if sid, err := helper.CurrentUserSID(); err == nil {
			if err := helper.InstallAdminTask(sid); err != nil {
				log.Printf("更新管理员启动任务失败: %v", err)
			}
		}
	}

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
	adminItem := menu.AddCheckbox("默认管理员方式启动", svc.GetConfig().RunAsAdmin)
	adminItem.OnClick(func(ctx *application.Context) {
		checked := ctx.IsChecked()
		if _, err := svc.SetRunAsAdmin(checked); err != nil {
			log.Printf("设置默认管理员方式启动失败: %v", err)
			rollback := svc.GetConfig().RunAsAdmin
			application.InvokeSync(func() { adminItem.SetChecked(rollback) })
			return
		}
		if !checked {
			// 关闭后尽量清理计划任务；普通权限删不掉时忽略（任务已不再被使用）。
			go func() {
				if err := helper.DeleteAdminTask(); err != nil {
					helper.Logf("删除管理员启动任务: %v", err)
				}
			}()
			return
		}
		if helper.IsElevated() {
			sid, err := helper.CurrentUserSID()
			if err == nil {
				err = helper.InstallAdminTask(sid)
			}
			if err != nil {
				log.Printf("创建管理员启动任务失败: %v", err)
				_, _ = svc.SetRunAsAdmin(false)
				return
			}
			svc.addLog("info", "当前已是管理员权限，已创建管理员启动任务；以后启动无需再确认 UAC")
			return
		}
		// 普通权限勾选：通过一次 UAC 启动提权助手创建计划任务，再由任务拉起管理员实例。
		// 取消 UAC 或创建失败则回滚配置并保持当前普通权限实例。
		go func() {
			sid, err := helper.CurrentUserSID()
			if err == nil {
				var code uint32
				code, err = helper.RunElevatedAndWait("--install-admin-task " + sid)
				if err == nil && code != 0 {
					err = fmt.Errorf("提权助手退出码 %d", code)
				}
			}
			if err != nil {
				log.Printf("创建管理员启动任务失败: %v", err)
				_, _ = svc.SetRunAsAdmin(false)
				return
			}
			svc.stopAll()
			svc.CloseForRelaunch()
			os.Exit(0)
		}()
	})
	menu.AddSeparator()
	menu.Add("退出").OnClick(func(_ *application.Context) {
		app.Quit()
	})
	tray.SetMenu(menu)

	// 在界面里切换「开机自启动」或自动连接保存配置后，同步托盘菜单的勾选状态。
	svc.setConfigListener(func(cfg AppConfig) {
		application.InvokeSync(func() {
			autoItem.SetChecked(cfg.AutoStart)
			adminItem.SetChecked(cfg.RunAsAdmin)
		})
	})

	// 文件传输进度弹窗：每次跨桌面复制 / 传输文件时自动弹出（默认隐藏）。
	svc.setTransferPopup(newTransferPopup(app))

	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}
