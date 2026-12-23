package main

import (
	"os"

	"changeme/internal/helper"
)

// handleHelperArgs handles the permission-helper modes and the elevated
// install/uninstall commands before the Wails UI starts:
//
//	--helper-service          Windows 服务入口（由 SCM 启动，LocalSystem）
//	--helper-worker           SYSTEM 令牌的会话内注入进程（由服务拉起）
//	--install-helper          以管理员身份安装/修复权限助手（弹消息框）
//	--install-helper-silent   安装/修复权限助手（NSIS 安装包调用，无消息框）
//	--uninstall-helper        卸载权限助手（弹消息框）
func handleHelperArgs(args []string) bool {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--helper-service":
			if err := helper.RunService(); err != nil {
				helper.Logf("helper service 退出: %v", err)
				os.Exit(1)
			}
			return true
		case "--helper-worker":
			if err := helper.WorkerMain(); err != nil {
				helper.Logf("helper worker 退出: %v", err)
				os.Exit(1)
			}
			return true
		case "--helper-worker-secure":
			if err := helper.SecureWorkerMain(); err != nil {
				helper.Logf("helper secure worker 退出: %v", err)
				os.Exit(1)
			}
			return true
		case "--install-helper":
			if err := helper.InstallService(); err != nil {
				helper.ShowMessage("WindowMouseFlow 权限助手", "安装失败："+err.Error())
			} else {
				helper.ShowMessage("WindowMouseFlow 权限助手", "权限助手已安装并启动。被控端现在可以控制 UAC 权限弹窗和管理员窗口。")
			}
			return true
		case "--install-helper-silent":
			if err := helper.InstallService(); err != nil {
				helper.Logf("静默安装权限助手失败: %v", err)
				os.Exit(1)
			}
			return true
		case "--uninstall-helper":
			if err := helper.UninstallService(); err != nil {
				helper.ShowMessage("WindowMouseFlow 权限助手", "卸载失败："+err.Error())
			} else {
				helper.ShowMessage("WindowMouseFlow 权限助手", "权限助手服务已卸载。")
			}
			return true
		case "--install-admin-task":
			// 提权助手模式：创建/更新「默认管理员方式启动」计划任务并立即触发它启动主程序。
			sid := ""
			if i+1 < len(args) {
				sid = args[i+1]
			}
			if err := helper.InstallAndRunAdminTask(sid); err != nil {
				helper.Logf("安装管理员启动任务失败: %v", err)
				os.Exit(1)
			}
			return true
		}
	}
	return false
}
