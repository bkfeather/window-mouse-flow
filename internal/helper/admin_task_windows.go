//go:build windows

package helper

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// AdminTaskName 是「默认管理员方式启动」使用的计划任务名。
// 该任务以当前用户交互令牌、最高权限（HighestAvailable）运行，可按需触发：
// 第一次开启时由提权助手创建，之后普通权限启动程序时只调用 schtasks /Run
// 即可无 UAC 提示地以管理员身份拉起新实例。
const AdminTaskName = "WindowMouseFlowElevated"

var (
	modShell32Admin = syscall.NewLazyDLL("shell32.dll")
	procShellExW    = modShell32Admin.NewProc("ShellExecuteExW")
)

// CurrentUserSID 返回当前进程令牌所属用户的 SID 字符串。
func CurrentUserSID() (string, error) {
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("读取当前用户令牌失败: %w", err)
	}
	if tu.User.Sid == nil {
		return "", errors.New("无法获取当前用户 SID")
	}
	return tu.User.Sid.String(), nil
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// adminTaskXML 生成计划任务 XML（UTF-16 文件内容在 InstallAdminTask 中编码）。
func adminTaskXML(exe, workDir, userSID string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Description>WindowMouseFlow 默认管理员方式启动任务（按需触发，以最高权限运行）</Description>
  </RegistrationInfo>
  <Triggers />
  <Principals>
    <Principal id="Author">
      <UserId>%s</UserId>
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>HighestAvailable</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <AllowHardTerminate>true</AllowHardTerminate>
    <StartWhenAvailable>false</StartWhenAvailable>
    <RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>
    <IdleSettings>
      <StopOnIdleEnd>false</StopOnIdleEnd>
      <RestartOnIdle>false</RestartOnIdle>
    </IdleSettings>
    <AllowStartOnDemand>true</AllowStartOnDemand>
    <Enabled>true</Enabled>
    <Hidden>false</Hidden>
    <RunOnlyIfIdle>false</RunOnlyIfIdle>
    <WakeToRun>false</WakeToRun>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Priority>7</Priority>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>%s</Command>
      <WorkingDirectory>%s</WorkingDirectory>
    </Exec>
  </Actions>
</Task>
`, xmlEscape(userSID), xmlEscape(exe), xmlEscape(workDir))
}

func encodeUTF16LEWithBOM(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := make([]byte, 2+len(u)*2)
	b[0], b[1] = 0xFF, 0xFE
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[2+i*2:], c)
	}
	return b
}

func runSchtasks(args ...string) (string, error) {
	exe := filepath.Join(os.Getenv("SystemRoot"), "System32", "schtasks.exe")
	if _, err := os.Stat(exe); err != nil {
		exe = "schtasks.exe"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("schtasks %s 失败: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// InstallAdminTask 创建或更新「默认管理员方式启动」计划任务。
// userSID 为空时使用当前进程用户；该调用需要管理员权限（由提权助手或已提权程序执行）。
func InstallAdminTask(userSID string) error {
	userSID = strings.TrimSpace(userSID)
	if userSID == "" {
		sid, err := CurrentUserSID()
		if err != nil {
			return err
		}
		userSID = sid
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("获取当前程序路径失败: %w", err)
	}
	exe = filepath.Clean(exe)
	content := encodeUTF16LEWithBOM(adminTaskXML(exe, filepath.Dir(exe), userSID))
	tmp, err := os.CreateTemp("", "windowmouseflow-admin-task-*.xml")
	if err != nil {
		return fmt.Errorf("创建计划任务临时文件失败: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if _, err := runSchtasks("/Create", "/TN", AdminTaskName, "/XML", tmpName, "/F"); err != nil {
		return err
	}
	return nil
}

// RunAdminTask 触发已创建的管理员计划任务（无需 UAC），由任务计划程序以最高权限启动程序。
func RunAdminTask() error {
	_, err := runSchtasks("/Run", "/TN", AdminTaskName)
	return err
}

// DeleteAdminTask 删除管理员计划任务；任务不存在时返回错误（调用方可忽略）。
func DeleteAdminTask() error {
	_, err := runSchtasks("/Delete", "/TN", AdminTaskName, "/F")
	return err
}

// InstallAndRunAdminTask 创建/更新管理员任务并立即触发它（用于 --install-admin-task 提权助手）。
func InstallAndRunAdminTask(userSID string) error {
	if err := InstallAdminTask(userSID); err != nil {
		return err
	}
	return RunAdminTask()
}

const (
	seeMaskNoCloseProcess = 0x00000040
	seeMaskNoAsync        = 0x00000100
	swShowNormal          = 1
)

// shellExecuteInfo 对应 Windows SHELLEXECUTEINFOW（64 位布局 112 字节）。
type shellExecuteInfo struct {
	cbSize         uint32
	fMask          uint32
	hwnd           windows.Handle
	lpVerb         *uint16
	lpFile         *uint16
	lpParameters   *uint16
	lpDirectory    *uint16
	nShow          int32
	hInstApp       windows.Handle
	lpIDList       uintptr
	lpClass        *uint16
	hkeyClass      windows.Handle
	dwHotKey       uint32
	hIconOrMonitor windows.Handle
	hProcess       windows.Handle
}

func init() {
	if unsafe.Sizeof(shellExecuteInfo{}) != 112 {
		panic("unexpected SHELLEXECUTEINFOW structure layout")
	}
}

// StartElevatedProcess 通过 UAC（ShellExecuteEx runas）启动当前程序的提权实例，返回进程句柄。
func StartElevatedProcess(args string) (windows.Handle, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, err
	}
	verb, _ := windows.UTF16PtrFromString("runas")
	file, _ := windows.UTF16PtrFromString(exe)
	var argPtr *uint16
	if strings.TrimSpace(args) != "" {
		argPtr, _ = windows.UTF16PtrFromString(args)
	}
	var dirPtr *uint16
	if wd, err := os.Getwd(); err == nil {
		dirPtr, _ = windows.UTF16PtrFromString(wd)
	}
	sei := shellExecuteInfo{
		cbSize:       uint32(unsafe.Sizeof(shellExecuteInfo{})),
		fMask:        seeMaskNoCloseProcess | seeMaskNoAsync,
		lpVerb:       verb,
		lpFile:       file,
		lpParameters: argPtr,
		lpDirectory:  dirPtr,
		nShow:        swShowNormal,
	}
	r, _, e := procShellExW.Call(uintptr(unsafe.Pointer(&sei)))
	if r == 0 {
		return 0, fmt.Errorf("ShellExecuteEx(runas) 失败: %v", e)
	}
	if sei.hProcess == 0 {
		return 0, errors.New("ShellExecuteEx(runas) 未返回进程句柄")
	}
	return sei.hProcess, nil
}

// RunElevatedAndWait 以管理员身份启动当前程序的指定参数模式并等待其退出，返回退出码。
func RunElevatedAndWait(args string) (uint32, error) {
	h, err := StartElevatedProcess(args)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(h)
	if _, err := windows.WaitForSingleObject(h, windows.INFINITE); err != nil {
		return 0, fmt.Errorf("等待提权进程结束失败: %w", err)
	}
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return 0, fmt.Errorf("读取提权进程退出码失败: %w", err)
	}
	return code, nil
}
