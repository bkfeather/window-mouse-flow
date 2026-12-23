//go:build windows

package helper

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// serviceSDDL grants the interactive user (IU) and service accounts the right
// to start/stop/query the helper service so the non-elevated GUI app can start
// it at launch and stop it (with both SYSTEM workers) when the app exits.
const serviceSDDL = "D:(A;;CCLCSWRPWPDTLOCRRC;;;SY)(A;;CCDCLCSWRPWPDTLOCRSDRCWDWO;;;BA)(A;;CCLCSWRPWPLOCRRC;;;IU)(A;;CCLCSWRPWPLOCRRC;;;SU)"

// enablePrivileges enables the privileges the LocalSystem service needs to
// duplicate winlogon's token and call CreateProcessAsUser in the console
// session. They are present but disabled by default on a service token.
func enablePrivileges() {
	// GetCurrentProcessToken 返回的是伪句柄，AdjustTokenPrivileges 需要真实令牌句柄。
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &tok); err != nil {
		logf("打开服务进程令牌失败: %v", err)
		return
	}
	defer tok.Close()
	for _, name := range []string{"SeDebugPrivilege", "SeAssignPrimaryTokenPrivilege", "SeIncreaseQuotaPrivilege"} {
		namep, err := windows.UTF16PtrFromString(name)
		if err != nil {
			continue
		}
		var luid windows.LUID
		if err := windows.LookupPrivilegeValue(nil, namep, &luid); err != nil {
			continue
		}
		var tp windows.Tokenprivileges
		tp.PrivilegeCount = 1
		tp.Privileges[0].Luid = luid
		tp.Privileges[0].Attributes = windows.SE_PRIVILEGE_ENABLED
		if err := windows.AdjustTokenPrivileges(tok, false, &tp, 0, nil, nil); err != nil {
			logf("启用特权 %s 失败: %v", name, err)
		}
	}
}

// RunService is the Windows service entry point (--helper-service).
func RunService() error {
	enablePrivileges()
	logf("service 入口启动 pid=%d", os.Getpid())
	if err := svc.Run(ServiceName, &serviceHandler{}); err != nil {
		logf("service 运行失败: %v", err)
		return err
	}
	return nil
}

type serviceHandler struct{}

func (h *serviceHandler) Execute(args []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	const accepted = svc.AcceptStop | svc.AcceptShutdown
	changes <- svc.Status{State: svc.StartPending}
	logf("service 启动")

	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		runWorkerLoop(stopCh)
	}()

	changes <- svc.Status{State: svc.Running, Accepts: accepted}
	for {
		select {
		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				changes <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				changes <- svc.Status{State: svc.StopPending}
				logf("service 停止")
				close(stopCh)
				<-doneCh
				return false, 0
			}
		}
	}
}

// runWorkerLoop keeps two worker processes alive in the active console
// session: the Default-desktop worker (normal windows) and the Winlogon
// secure-desktop worker (UAC prompt / lock screen). Both are restarted if they
// exit or when the console session changes (user switch / logoff / reboot).
func runWorkerLoop(stopCh <-chan struct{}) {
	var defWorker, secWorker *workerProc
	defer func() {
		if defWorker != nil {
			defWorker.kill()
		}
		if secWorker != nil {
			secWorker.kill()
		}
	}()
	lastErr := map[bool]string{}
	lastErrAt := map[bool]time.Time{}
	logSpawnErr := func(secure bool, sid uint32, err error) {
		msg := err.Error()
		if lastErr[secure] != msg || time.Since(lastErrAt[secure]) > 60*time.Second {
			role := "default worker"
			if secure {
				role = "secure worker"
			}
			logf("启动 %s 失败 (session %d): %v", role, sid, err)
			lastErr[secure] = msg
			lastErrAt[secure] = time.Now()
		}
	}
	for {
		select {
		case <-stopCh:
			return
		default:
		}
		sid := activeConsoleSessionID()
		if defWorker != nil && (defWorker.session != sid || defWorker.exited()) {
			logf("default worker(pid=%d) 已退出或会话变化，准备重启", defWorker.pid)
			defWorker.kill()
			defWorker = nil
		}
		if secWorker != nil && (secWorker.session != sid || secWorker.exited()) {
			logf("secure worker(pid=%d) 已退出或会话变化，准备重启", secWorker.pid)
			secWorker.kill()
			secWorker = nil
		}
		if sid != 0xFFFFFFFF {
			if defWorker == nil {
				wp, err := spawnWorker(sid, false)
				if err != nil {
					logSpawnErr(false, sid, err)
				} else {
					logf("default worker 已启动 pid=%d session=%d", wp.pid, sid)
					defWorker = wp
				}
			}
			if secWorker == nil {
				wp, err := spawnWorker(sid, true)
				if err != nil {
					logSpawnErr(true, sid, err)
				} else {
					logf("secure worker 已启动 pid=%d session=%d", wp.pid, sid)
					secWorker = wp
				}
			}
		}
		select {
		case <-stopCh:
			return
		case <-time.After(1 * time.Second):
		}
	}
}

type workerProc struct {
	h       windows.Handle
	pid     uint32
	session uint32
}

func (w *workerProc) exited() bool {
	ev, _ := windows.WaitForSingleObject(w.h, 0)
	return ev == windows.WAIT_OBJECT_0
}

func (w *workerProc) kill() {
	if w == nil {
		return
	}
	_ = windows.TerminateProcess(w.h, 1)
	_, _ = windows.WaitForSingleObject(w.h, 2000)
	_ = windows.CloseHandle(w.h)
}

func activeConsoleSessionID() uint32 {
	r, _, _ := procWTSGetActiveConsoleSessionId.Call()
	return uint32(r)
}

// spawnWorker starts a worker in the given session with the SYSTEM token of
// that session's winlogon.exe: the default worker on winsta0\default, or the
// secure worker directly on WinSta0\Winlogon so its initial thread belongs to
// the secure desktop.
func spawnWorker(sessionID uint32, secure bool) (*workerProc, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if exe, err = filepath.Abs(exe); err != nil {
		return nil, err
	}

	winlogonPID, err := findProcessInSession("winlogon.exe", sessionID)
	if err != nil {
		return nil, err
	}
	ph, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, winlogonPID)
	if err != nil {
		return nil, fmt.Errorf("打开 winlogon 进程失败: %w", err)
	}
	defer windows.CloseHandle(ph)

	var tok windows.Token
	if err := windows.OpenProcessToken(ph, windows.TOKEN_DUPLICATE|windows.TOKEN_ASSIGN_PRIMARY|windows.TOKEN_QUERY, &tok); err != nil {
		return nil, fmt.Errorf("打开 winlogon 令牌失败: %w", err)
	}
	defer tok.Close()

	var dup windows.Token
	if err := windows.DuplicateTokenEx(tok, windows.MAXIMUM_ALLOWED, nil, windows.SecurityImpersonation, windows.TokenPrimary, &dup); err != nil {
		return nil, fmt.Errorf("复制 SYSTEM 令牌失败: %w", err)
	}
	defer dup.Close()

	var env *uint16
	haveEnv := false
	if err := windows.CreateEnvironmentBlock(&env, dup, false); err == nil && env != nil {
		haveEnv = true
		defer windows.DestroyEnvironmentBlock(env)
	}

	appName, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return nil, err
	}
	workerArg := "--helper-worker"
	desktopName := `winsta0\default`
	if secure {
		workerArg = "--helper-worker-secure"
		desktopName = `WinSta0\Winlogon`
	}
	cmdLine, err := windows.UTF16PtrFromString(`"` + exe + `" ` + workerArg)
	if err != nil {
		return nil, err
	}
	desktop, err := windows.UTF16PtrFromString(desktopName)
	if err != nil {
		return nil, err
	}
	si := windows.StartupInfo{
		Cb:      uint32(unsafe.Sizeof(windows.StartupInfo{})),
		Desktop: desktop,
	}
	var pi windows.ProcessInformation
	flags := uint32(windows.CREATE_NO_WINDOW)
	if haveEnv {
		flags |= windows.CREATE_UNICODE_ENVIRONMENT
	}
	if err := windows.CreateProcessAsUser(dup, appName, cmdLine, nil, nil, false, flags, env, nil, &si, &pi); err != nil {
		return nil, fmt.Errorf("CreateProcessAsUser 失败: %w", err)
	}
	_ = windows.CloseHandle(pi.Thread)
	return &workerProc{h: pi.Process, pid: pi.ProcessId, session: sessionID}, nil
}

func findProcessInSession(exeName string, sessionID uint32) (uint32, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(snap)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := windows.Process32First(snap, &entry); err != nil {
		return 0, err
	}
	for {
		name := windows.UTF16ToString(entry.ExeFile[:])
		if strings.EqualFold(name, exeName) {
			var sid uint32
			if err := windows.ProcessIdToSessionId(entry.ProcessID, &sid); err == nil && sid == sessionID {
				return entry.ProcessID, nil
			}
		}
		if err := windows.Process32Next(snap, &entry); err != nil {
			break
		}
	}
	return 0, fmt.Errorf("会话 %d 中未找到进程 %s", sessionID, exeName)
}

// InstallService registers and starts the helper service (requires admin).
// If the service already exists it is stopped, removed and recreated with the
// current executable path.
func InstallService() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if exe, err = filepath.Abs(exe); err != nil {
		return err
	}
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("连接服务管理器失败（需要管理员权限）: %w", err)
	}
	defer m.Disconnect()

	// 清理旧服务：包括 1.2.1 之前的服务名 GoDeskFlowHelper。
	if err := stopAndDeleteService(m, LegacyServiceName); err != nil {
		logf("删除旧服务 %s 失败: %v", LegacyServiceName, err)
	}
	if err := stopAndDeleteService(m, ServiceName); err != nil {
		logf("删除旧服务失败: %v", err)
	}

	cfg := mgr.Config{
		DisplayName: "WindowMouseFlow 权限助手",
		Description: "WindowMouseFlow 权限助手：在被控端 UAC 安全桌面与管理员窗口注入键鼠输入",
		StartType:   mgr.StartAutomatic,
		ServiceType: windows.SERVICE_WIN32_OWN_PROCESS,
	}
	s, err := m.CreateService(ServiceName, exe, cfg, "--helper-service")
	if err != nil {
		return fmt.Errorf("创建服务失败: %w", err)
	}
	defer s.Close()
	// 允许交互用户启停服务：程序启动时拉起、退出时停止（连同两个 worker 一起结束）。
	if out, serr := exec.Command("sc.exe", "sdset", ServiceName, serviceSDDL).CombinedOutput(); serr != nil {
		logf("设置服务安全描述符失败: %v (%s)", serr, strings.TrimSpace(string(out)))
	}
	if err := s.Start(); err != nil {
		return fmt.Errorf("启动服务失败: %w", err)
	}
	logf("服务安装并启动成功: %s", exe)
	return nil
}

// openServiceForControl opens the SCM and the helper service with only the
// rights an interactive user has been granted (query status / start / stop).
func openServiceForControl(name string) (scm windows.Handle, svcHandle windows.Handle, err error) {
	scm, err = windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return 0, 0, err
	}
	namep, err := windows.UTF16PtrFromString(name)
	if err != nil {
		_ = windows.CloseServiceHandle(scm)
		return 0, 0, err
	}
	h, err := windows.OpenService(scm, namep, windows.SERVICE_QUERY_STATUS|windows.SERVICE_START|windows.SERVICE_STOP)
	if err != nil {
		_ = windows.CloseServiceHandle(scm)
		return 0, 0, err
	}
	return scm, h, nil
}

func queryServiceState(h windows.Handle) (uint32, error) {
	var ssp windows.SERVICE_STATUS_PROCESS
	var needed uint32
	if err := windows.QueryServiceStatusEx(h, windows.SC_STATUS_PROCESS_INFO, (*byte)(unsafe.Pointer(&ssp)), uint32(unsafe.Sizeof(ssp)), &needed); err != nil {
		return 0, err
	}
	return ssp.CurrentState, nil
}

// StartService starts the helper service if it is installed and stopped.
// It is a no-op when the service is not installed or the caller lacks the
// start right (for example services created by versions <= 1.2.1, which are
// recreated with the new security descriptor by the installer / repair button).
func StartService() error {
	scm, h, err := openServiceForControl(ServiceName)
	if err != nil {
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return nil
		}
		return err
	}
	defer windows.CloseServiceHandle(h)
	defer windows.CloseServiceHandle(scm)

	st, err := queryServiceState(h)
	if err != nil {
		return err
	}
	if st == windows.SERVICE_RUNNING || st == windows.SERVICE_START_PENDING {
		return nil
	}
	if err := windows.StartService(h, 0, nil); err != nil && !errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
		return err
	}
	// 等待服务进入运行状态（最多 3 秒），让 worker 尽快就绪。
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if st, qerr := queryServiceState(h); qerr == nil && st == windows.SERVICE_RUNNING {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil
}

// StopService stops the helper service. The service handler terminates both
// SYSTEM worker processes before the service exits, so closing the GUI app
// leaves no helper sub-process behind. Not installed / not running is a no-op.
func StopService() error {
	scm, h, err := openServiceForControl(ServiceName)
	if err != nil {
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return nil
		}
		return err
	}
	defer windows.CloseServiceHandle(h)
	defer windows.CloseServiceHandle(scm)

	st, err := queryServiceState(h)
	if err != nil {
		return err
	}
	if st == windows.SERVICE_STOPPED || st == windows.SERVICE_STOP_PENDING {
		return nil
	}
	var status windows.SERVICE_STATUS
	if err := windows.ControlService(h, windows.SERVICE_CONTROL_STOP, &status); err != nil {
		if errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
			return nil
		}
		return err
	}
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if st, qerr := queryServiceState(h); qerr == nil && st == windows.SERVICE_STOPPED {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil
}

// UninstallService stops and removes the helper service. Removing a service
// that is not installed is not an error.
func UninstallService() error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("连接服务管理器失败（需要管理员权限）: %w", err)
	}
	defer m.Disconnect()
	err1 := stopAndDeleteService(m, ServiceName)
	err2 := stopAndDeleteService(m, LegacyServiceName)
	if err1 != nil {
		return err1
	}
	return err2
}

func stopAndDeleteService(m *mgr.Mgr, name string) error {
	s, err := m.OpenService(name)
	if err != nil {
		return nil // 未安装
	}
	defer s.Close()
	if st, err := s.Query(); err == nil && st.State != svc.Stopped {
		_, _ = s.Control(svc.Stop)
		deadline := time.Now().Add(6 * time.Second)
		for time.Now().Before(deadline) {
			st, err := s.Query()
			if err != nil || st.State == svc.Stopped {
				break
			}
			time.Sleep(150 * time.Millisecond)
		}
	}
	if err := s.Delete(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
		return fmt.Errorf("删除服务 %s 失败: %w", name, err)
	}
	return nil
}

// ShowMessage displays a native message box (used by the install/uninstall
// CLI modes, which run elevated without a console).
func ShowMessage(title, text string) {
	t, _ := windows.UTF16PtrFromString(title)
	m, _ := windows.UTF16PtrFromString(text)
	const mbIconInformation = 0x00000040
	const mbTopmost = 0x00040000
	procMessageBoxW.Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), mbIconInformation|mbTopmost)
}

// IsElevated 返回当前进程是否以管理员（提升）权限运行。
func IsElevated() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}

// RelaunchElevated starts the current executable elevated with the given
// argument string (shows a UAC prompt).
func RelaunchElevated(args string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	verb, _ := windows.UTF16PtrFromString("runas")
	file, _ := windows.UTF16PtrFromString(exe)
	argp, _ := windows.UTF16PtrFromString(args)
	const swShowNormal = 1
	r, _, e := procShellExecuteW.Call(0,
		uintptr(unsafe.Pointer(verb)),
		uintptr(unsafe.Pointer(file)),
		uintptr(unsafe.Pointer(argp)),
		0, swShowNormal)
	if r <= 32 {
		return fmt.Errorf("ShellExecute(runas) 失败: %v (code %d)", e, r)
	}
	return nil
}
