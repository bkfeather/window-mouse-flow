package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

	"changeme/internal/configdb"
	"changeme/internal/helper"
	"changeme/internal/kvm"
)

// appVersion 是当前程序版本号（与 build/config.yml 中的 version 保持一致）。
const appVersion = "1.4.2"

const (
	// configGroup / configKey 是本地配置数据库中的 bucket 与记录名
	// （记录实际名为 app-config.mcnf，见 internal/configdb）。
	configGroup = "windowmouseflow"
	configKey   = "app-config"

	maxLogHistory = 200

	// 启动时自动连接被控端的重试策略：服务端可能比本机晚启动。
	// autoReconnectDelay 是启动自动连接 / 自动监听的持续重试间隔：
	// 会一直按配置尝试，直到成功或被用户手动停止/切换模式。
	autoReconnectDelay = 3 * time.Second
)

// AppConfig is the persistent local configuration stored in the bbolt database
// (%APPDATA%\WindowMouseFlow\lconf\conf.mdb) and edited from the UI.
type AppConfig struct {
	Name        string `json:"name"`        // 本机显示名称
	Port        int    `json:"port"`        // 服务端监听端口
	Side        string `json:"side"`        // 被控端屏幕相对本机的位置: right | left
	ServerAddr  string `json:"serverAddr"`  // 客户端连接的服务端地址
	AutoStart   bool   `json:"autoStart"`   // 开机自启动（写入当前用户 Run 注册表项）
	AutoConnect bool   `json:"autoConnect"` // 启动后按上次使用的模式自动监听 / 连接
	RunAsAdmin  bool   `json:"runAsAdmin"`  // 默认以管理员身份启动（托盘勾选后立即提权重启；解决提升权限前台窗口下低级钩子收不到输入）
	LastMode    string `json:"lastMode"`    // 上次成功使用的模式: "" | server | client（后端维护）
}

func defaultConfig() AppConfig {
	return AppConfig{
		Name:        kvm.DefaultName(),
		Port:        kvm.DefaultPort,
		Side:        kvm.SideRight,
		AutoConnect: true,
	}
}

func normalizeConfig(cfg AppConfig) AppConfig {
	cfg.Name = strings.TrimSpace(cfg.Name)
	if cfg.Name == "" {
		cfg.Name = kvm.DefaultName()
	}
	if cfg.Port <= 0 || cfg.Port > 65535 {
		cfg.Port = kvm.DefaultPort
	}
	if cfg.Side != kvm.SideLeft && cfg.Side != kvm.SideRight {
		cfg.Side = kvm.SideRight
	}
	cfg.ServerAddr = strings.TrimSpace(cfg.ServerAddr)
	if cfg.LastMode != kvm.RoleServer && cfg.LastMode != kvm.RoleClient {
		cfg.LastMode = ""
	}
	return cfg
}

func validateConfig(cfg *AppConfig) error {
	cfg.Name = strings.TrimSpace(cfg.Name)
	if cfg.Name == "" {
		cfg.Name = kvm.DefaultName()
	}
	if cfg.Port <= 0 || cfg.Port > 65535 {
		return fmt.Errorf("端口必须在 1-65535 之间")
	}
	if cfg.Side != kvm.SideLeft && cfg.Side != kvm.SideRight {
		return fmt.Errorf("被控端屏幕位置只能是 right 或 left")
	}
	cfg.ServerAddr = strings.TrimSpace(cfg.ServerAddr)
	return nil
}

// FlowService is the Wails-bound service that drives the KVM endpoint and
// pushes status / log / clipboard / transfer events to the frontend.
type FlowService struct {
	mu     sync.Mutex
	server *kvm.Server
	client *kvm.Client
	status kvm.Status

	db             *configdb.DB
	dbPath         string
	cfg            AppConfig
	configLoaded   bool
	configListener func(AppConfig)
	logs           []kvm.LogEvent
	autoCancel     context.CancelFunc

	popup       *transferPopup
	transfers   map[string]kvm.TransferEvent // 各方向最近一次文件传输状态
	helperProxy *helper.Proxy                // SYSTEM 权限助手转发器（UAC 安全桌面 / 管理员窗口注入）
}

// LocalInfo describes this machine for the UI.
type LocalInfo struct {
	Name            string   `json:"name"`
	IPs             []string `json:"ips"`
	ScreenW         int      `json:"screenW"`
	ScreenH         int      `json:"screenH"`
	DefaultPort     int      `json:"defaultPort"`
	RecvDir         string   `json:"recvDir"`
	Hotkey          string   `json:"hotkey"`
	DBPath          string   `json:"dbPath"`
	Version         string   `json:"version"`
	HelperConnected bool     `json:"helperConnected"`
}

// NewFlowService creates the service with an idle status.
func NewFlowService() *FlowService {
	return &FlowService{
		status:      kvm.Status{State: kvm.StateStopped},
		cfg:         defaultConfig(),
		transfers:   map[string]kvm.TransferEvent{},
		helperProxy: helper.NewProxy(kvm.LocalInjector()),
	}
}

// prepare loads the local configuration before the tray/window are built so
// the tray menu can already reflect the saved autostart state. It is
// idempotent: ServiceStartup calls initConfigStore again and gets the same data.
func (s *FlowService) prepare() {
	s.initConfigStore()
}

// setConfigListener registers a callback invoked whenever the persistent
// configuration changes (UI save, tray toggle, auto-connect remembering mode).
func (s *FlowService) setConfigListener(fn func(AppConfig)) {
	s.mu.Lock()
	s.configListener = fn
	s.mu.Unlock()
}

func (s *FlowService) notifyConfigChanged(cfg AppConfig) {
	s.mu.Lock()
	fn := s.configListener
	s.mu.Unlock()
	emitEvent("flow:config", cfg)
	if fn != nil {
		fn(cfg)
	}
}

// ServiceStartup is called by Wails when the application starts. It opens the
// local configuration database, reconciles the autostart registration and
// starts the previous mode (server listen or client connect) if enabled.
func (s *FlowService) ServiceStartup(ctx context.Context, options application.ServiceOptions) error {
	s.initConfigStore()

	// 程序启动时拉起权限助手服务（若已安装且处于停止状态）；退出时再停止，
	// 保证关闭程序后不残留任何助手子进程。
	if err := helper.StartService(); err != nil {
		s.addLog("warn", "启动权限助手服务失败: %v", err)
	}

	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()

	// 安装包安装时会写入开机自启动项；若配置要求开机自启动，这里刷新一次
	// 注册表路径，保证程序移动/重装后仍指向当前可执行文件。
	if cfg.AutoStart {
		if err := s.setAutostart(true); err != nil {
			s.addLog("warn", "同步开机自启动注册表项失败: %v", err)
		}
	}

	// 启动后按上次使用的模式自动监听 / 连接。
	if cfg.AutoConnect && cfg.LastMode != "" {
		go s.autoStart(cfg.LastMode)
	}
	return nil
}

// ServiceShutdown is called by Wails when the application quits.
func (s *FlowService) ServiceShutdown() error {
	s.stopAll()
	s.mu.Lock()
	db := s.db
	s.db = nil
	s.mu.Unlock()
	if db != nil {
		_ = db.Close()
	}
	// 关闭程序时停止权限助手服务：服务退出时会结束 default / secure 两个
	// SYSTEM worker 子进程，关闭后不再残留任何 window-mouse-flow 进程。
	if err := helper.StopService(); err != nil {
		s.addLog("warn", "停止权限助手服务失败: %v", err)
	}
	return nil
}

func emitEvent(name string, data any) {
	app := application.Get()
	if app == nil || app.Event == nil {
		return
	}
	app.Event.Emit(name, data)
}

func (s *FlowService) addLog(level, format string, args ...any) {
	ev := kvm.LogEvent{
		Level:   level,
		Message: fmt.Sprintf(format, args...),
		Time:    time.Now().Format("15:04:05"),
	}
	s.mu.Lock()
	s.logs = append(s.logs, ev)
	if len(s.logs) > maxLogHistory {
		s.logs = append([]kvm.LogEvent(nil), s.logs[len(s.logs)-maxLogHistory:]...)
	}
	s.mu.Unlock()
	emitEvent("flow:log", ev)
}

func (s *FlowService) callbacks() kvm.Callbacks {
	return kvm.Callbacks{
		OnStatus: func(st kvm.Status) {
			s.mu.Lock()
			s.status = st
			s.mu.Unlock()
			emitEvent("flow:status", st)
		},
		OnLog: func(level, msg string) {
			s.addLog(level, "%s", msg)
		},
		OnClipboard: func(ev kvm.ClipboardEvent) {
			emitEvent("flow:clipboard", ev)
		},
		OnTransfer: func(ev kvm.TransferEvent) {
			s.recordTransfer(ev)
			emitEvent("flow:transfer", ev)
			s.mu.Lock()
			popup := s.popup
			s.mu.Unlock()
			if popup != nil {
				popup.onTransfer(ev)
			}
		},
	}
}

// ---- 本地配置数据库 ----

// initConfigStore opens the bbolt database and loads the saved configuration.
// Subsequent calls are no-ops.
func (s *FlowService) initConfigStore() {
	s.mu.Lock()
	if s.configLoaded {
		s.mu.Unlock()
		return
	}
	s.configLoaded = true
	s.mu.Unlock()

	path, err := configdb.DefaultPath()
	if err != nil {
		s.addLog("warn", "获取本地配置数据库路径失败，配置将无法持久化: %v", err)
	} else if db, err := configdb.Open(path); err != nil {
		s.addLog("warn", "打开本地配置数据库失败，配置将无法持久化: %v", err)
	} else {
		s.mu.Lock()
		s.db = db
		s.dbPath = path
		s.mu.Unlock()
	}

	// 默认值 → 系统实际的自启动注册状态 → 数据库记录（记录中存在的字段覆盖前者）。
	cfg := defaultConfig()
	actualAuto, autoErr := s.autostartEnabled()
	if autoErr == nil && actualAuto {
		cfg.AutoStart = true
	}
	s.mu.Lock()
	db := s.db
	s.mu.Unlock()
	if db != nil {
		found, err := db.GetJSON(configGroup, configKey, &cfg)
		if err != nil {
			s.addLog("warn", "读取本地配置失败，使用默认配置: %v", err)
		} else if found {
			s.addLog("info", "已从本地配置数据库加载配置")
		} else if s.importLegacyConfig(db, &cfg) {
			s.addLog("info", "已从旧版配置数据库导入配置")
		}
	}
	if autoErr == nil && actualAuto {
		// 安装包写入的自启动项生效时以系统实际状态为准。
		cfg.AutoStart = true
	}
	cfg = normalizeConfig(cfg)

	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()
}

// importLegacyConfig 尝试从 1.2.0 及以前版本的配置数据库
// （%APPDATA%\GoDeskFlow\lconf\conf.mdb，bucket = godeskflow）导入配置。
func (s *FlowService) importLegacyConfig(db *configdb.DB, cfg *AppConfig) bool {
	oldPath, err := configdb.DefaultLegacyPath()
	if err != nil || oldPath == "" {
		return false
	}
	if _, statErr := os.Stat(oldPath); statErr != nil {
		return false
	}
	oldDB, err := configdb.OpenReadOnly(oldPath)
	if err != nil {
		return false
	}
	defer oldDB.Close()
	var old AppConfig
	found, err := oldDB.GetJSON(configdb.LegacyGroup, configKey, &old)
	if err != nil || !found {
		return false
	}
	if err := db.SaveJSON(configGroup, configKey, old); err != nil {
		return false
	}
	*cfg = old
	return true
}

// saveConfig writes cfg into the local database.
func (s *FlowService) saveConfig(cfg AppConfig) error {
	s.mu.Lock()
	db := s.db
	s.mu.Unlock()
	if db == nil {
		return errors.New("本地配置数据库不可用")
	}
	return db.SaveJSON(configGroup, configKey, cfg)
}

// rememberConfig updates backend-managed config fields after a successful
// start / connect and persists the result.
func (s *FlowService) rememberConfig(mutate func(*AppConfig)) {
	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	mutate(&cfg)
	cfg = normalizeConfig(cfg)
	if err := s.saveConfig(cfg); err != nil {
		s.addLog("warn", "保存配置到本地数据库失败: %v", err)
	}
	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()
	s.notifyConfigChanged(cfg)
}

func (s *FlowService) autostartEnabled() (bool, error) {
	app := application.Get()
	if app == nil || app.Autostart == nil {
		return false, errors.New("autostart manager unavailable")
	}
	return app.Autostart.IsEnabled()
}

func (s *FlowService) setAutostart(enabled bool) error {
	app := application.Get()
	if app == nil || app.Autostart == nil {
		return errors.New("autostart manager unavailable")
	}
	if enabled {
		return app.Autostart.Enable()
	}
	return app.Autostart.Disable()
}

// GetConfig returns the current persistent configuration.
func (s *FlowService) GetConfig() AppConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

// SaveConfig validates and persists the configuration in the local database.
// Toggling AutoStart also updates the current user's Run registry key.
func (s *FlowService) SaveConfig(cfg AppConfig) (AppConfig, error) {
	s.mu.Lock()
	cur := s.cfg
	s.mu.Unlock()

	if err := validateConfig(&cfg); err != nil {
		return cur, err
	}
	// LastMode 由后端根据实际使用情况维护，界面传入的值不生效。
	cfg.LastMode = cur.LastMode

	if cfg.AutoStart != cur.AutoStart {
		if err := s.setAutostart(cfg.AutoStart); err != nil {
			return cur, fmt.Errorf("设置开机自启动失败: %w", err)
		}
	}
	if err := s.saveConfig(cfg); err != nil {
		return cur, err
	}
	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()
	if cur.AutoConnect && !cfg.AutoConnect {
		// 关闭「启动后自动连接」后停止后台自动重试（不断开当前已建立的连接）。
		s.cancelAutoLoop()
	}
	s.notifyConfigChanged(cfg)
	return cfg, nil
}

// SetAutoStart enables or disables launching WindowMouseFlow at user login and
// persists the setting. Used by the tray menu checkbox.
func (s *FlowService) SetAutoStart(enabled bool) (AppConfig, error) {
	s.mu.Lock()
	cur := s.cfg
	s.mu.Unlock()
	if cur.AutoStart == enabled {
		return cur, nil
	}
	if err := s.setAutostart(enabled); err != nil {
		return cur, fmt.Errorf("设置开机自启动失败: %w", err)
	}
	next := cur
	next.AutoStart = enabled
	if err := s.saveConfig(next); err != nil {
		// 保存失败时回滚注册表状态，保持配置与系统一致。
		_ = s.setAutostart(!enabled)
		return cur, err
	}
	s.mu.Lock()
	s.cfg = next
	s.mu.Unlock()
	if enabled {
		s.addLog("info", "开机自启动已开启")
	} else {
		s.addLog("info", "开机自启动已关闭")
	}
	s.notifyConfigChanged(next)
	return next, nil
}

// SetRunAsAdmin 开启/关闭「默认管理员方式启动」并持久化到本地配置库。
// 开启后由托盘/启动流程通过 UAC 提权重启程序，使低级键鼠钩子能接收
// Snipaste 置顶图片等管理员窗口处于前台时的输入。
func (s *FlowService) SetRunAsAdmin(enabled bool) (AppConfig, error) {
	s.mu.Lock()
	cur := s.cfg
	s.mu.Unlock()
	if cur.RunAsAdmin == enabled {
		return cur, nil
	}
	next := cur
	next.RunAsAdmin = enabled
	if err := s.saveConfig(next); err != nil {
		return cur, err
	}
	s.mu.Lock()
	s.cfg = next
	s.mu.Unlock()
	if enabled {
		s.addLog("info", "已开启默认管理员方式启动")
	} else {
		s.addLog("info", "已关闭默认管理员方式启动（当前进程权限不变，下次启动生效）")
	}
	s.notifyConfigChanged(next)
	return next, nil
}

// CloseForRelaunch 在提权重启前关闭本地配置数据库，使新进程能立即打开数据库。
// 不停止权限助手服务，新进程启动后会继续使用同一个服务。
func (s *FlowService) CloseForRelaunch() {
	s.mu.Lock()
	db := s.db
	s.db = nil
	s.dbPath = ""
	s.mu.Unlock()
	if db != nil {
		_ = db.Close()
	}
}

// GetLogs returns the recent log history (oldest first). The UI loads it on
// mount so logs emitted during startup auto-connect are not lost.
func (s *FlowService) GetLogs() []kvm.LogEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]kvm.LogEvent(nil), s.logs...)
}

// setTransferPopup wires the small popup window that shows copy progress.
func (s *FlowService) setTransferPopup(p *transferPopup) {
	s.mu.Lock()
	s.popup = p
	s.mu.Unlock()
}

func (s *FlowService) recordTransfer(ev kvm.TransferEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.transfers == nil {
		s.transfers = map[string]kvm.TransferEvent{}
	}
	if ev.State == "cancelled" {
		delete(s.transfers, ev.Direction)
		return
	}
	s.transfers[ev.Direction] = ev
}

// GetTransfers returns the latest transfer state per direction ("recv" / "send").
// The popup window loads it on startup / resyncs with it while a transfer runs.
func (s *FlowService) GetTransfers() []kvm.TransferEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]kvm.TransferEvent, 0, len(s.transfers))
	if ev, ok := s.transfers["recv"]; ok {
		out = append(out, ev)
	}
	if ev, ok := s.transfers["send"]; ok {
		out = append(out, ev)
	}
	return out
}

// HideTransferPopup hides the transfer progress popup window (close button).
func (s *FlowService) HideTransferPopup() {
	s.mu.Lock()
	popup := s.popup
	s.mu.Unlock()
	if popup != nil {
		popup.Hide()
	}
}

// ---- 端点控制 ----

// cancelAutoLoop stops the background auto-connect / auto-start retry loop
// without touching any active connection.
func (s *FlowService) cancelAutoLoop() {
	s.mu.Lock()
	cancel := s.autoCancel
	s.autoCancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *FlowService) stopAll() {
	s.cancelAutoLoop()
	s.mu.Lock()
	srv, cli := s.server, s.client
	s.server, s.client = nil, nil
	s.mu.Unlock()
	if srv != nil {
		srv.Stop()
	}
	if cli != nil {
		cli.Disconnect()
	}
}

// autoStart runs the previously used mode on application startup and keeps
// retrying according to the saved configuration until the user stops it.
func (s *FlowService) autoStart(mode string) {
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.autoCancel = cancel
	cfg := s.cfg
	s.mu.Unlock()
	defer cancel()

	switch mode {
	case kvm.RoleServer:
		s.autoStartServer(ctx, cfg.Port, cfg.Name, cfg.Side)
	case kvm.RoleClient:
		s.autoConnectClient(ctx, cfg.ServerAddr, cfg.Name)
	}
}

// autoSleep waits for the retry interval. It returns false when ctx is done.
func autoSleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// autoStartServer keeps trying to listen on the saved port until it succeeds or
// the user stops / switches mode. Failures are logged on the first attempt,
// when the error changes, and then every 10 attempts to avoid log flooding.
func (s *FlowService) autoStartServer(ctx context.Context, port int, name, side string) {
	attempt := 0
	lastErr := ""
	for {
		if ctx.Err() != nil {
			return
		}
		attempt++
		st, err := s.startServerInstance(port, name, side)
		if err == nil {
			s.addLog("info", "启动时已按上次配置启动服务端（监听 %s）", st.LocalAddr)
			return
		}
		if ctx.Err() != nil {
			return
		}
		msg := err.Error()
		if attempt == 1 || attempt%10 == 0 || msg != lastErr {
			s.addLog("warn", "自动启动服务端失败（端口 %d，第 %d 次）: %v；%s 后继续重试", port, attempt, err, autoReconnectDelay)
		}
		lastErr = msg
		if !autoSleep(ctx, autoReconnectDelay) {
			return
		}
	}
}

// autoConnectClient keeps the client connected to the saved server address: it
// retries until the server is reachable, reconnects automatically when the
// connection drops, and only stops when the user disconnects / switches mode
// or turns off「启动后自动连接」.
func (s *FlowService) autoConnectClient(ctx context.Context, addr, name string) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		s.addLog("warn", "上次模式为被控端，但未配置服务端地址，跳过自动连接")
		return
	}
	attempt := 0
	lastErr := ""
	for {
		if ctx.Err() != nil {
			return
		}
		attempt++
		cli := kvm.NewClient(kvm.Config{Role: kvm.RoleClient, Name: name, ServerAddr: addr}, s.callbacks())
		cli.SetInputInjector(s.helperProxy)
		s.mu.Lock()
		if ctx.Err() != nil {
			s.mu.Unlock()
			return
		}
		s.client = cli
		s.status = cli.Status()
		s.mu.Unlock()

		err := cli.Connect()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			msg := err.Error()
			if attempt == 1 || attempt%10 == 0 || msg != lastErr {
				s.addLog("warn", "自动连接服务端 %s 失败（第 %d 次）: %v；%s 后继续重试", addr, attempt, err, autoReconnectDelay)
			}
			lastErr = msg
			if !autoSleep(ctx, autoReconnectDelay) {
				return
			}
			continue
		}

		// 连接成功：记住本次配置并等待连接结束。
		attempt, lastErr = 0, ""
		if ctx.Err() != nil {
			cli.Disconnect()
			return
		}
		s.rememberConfig(func(c *AppConfig) {
			c.LastMode = kvm.RoleClient
			c.ServerAddr = addr
			c.Name = name
		})
		s.addLog("info", "已按配置连接到服务端 %s（连接断开后会自动重连）", addr)

		done := cli.Done()
		if done == nil {
			// 会话在 Connect 返回后立即结束：按断线重连处理。
			if !autoSleep(ctx, autoReconnectDelay) {
				return
			}
			continue
		}
		select {
		case <-done:
			if ctx.Err() != nil {
				return // 用户手动断开 / 切换模式
			}
			s.addLog("warn", "与服务端 %s 的连接已断开，%s 后自动重连", addr, autoReconnectDelay)
			if !autoSleep(ctx, autoReconnectDelay) {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// StartServer starts the main-machine mode (KVM server) on the given TCP port.
// side is "right" or "left" and says where the client screen sits relative to
// this machine's cursor edge.
func (s *FlowService) StartServer(port int, name string, side string) (kvm.Status, error) {
	if port <= 0 || port > 65535 {
		port = kvm.DefaultPort
	}
	if strings.TrimSpace(name) == "" {
		name = kvm.DefaultName()
	}
	if side != kvm.SideLeft {
		side = kvm.SideRight
	}
	st, err := s.startServer(port, name, side)
	if err != nil {
		s.addLog("error", "监听端口 %d 失败: %v", port, err)
		return st, err
	}
	s.rememberConfig(func(c *AppConfig) {
		c.LastMode = kvm.RoleServer
		c.Port = port
		c.Name = name
		c.Side = side
	})
	return st, nil
}

// startServer stops whatever was running (and any auto loop) and starts a
// fresh server endpoint.
func (s *FlowService) startServer(port int, name string, side string) (kvm.Status, error) {
	s.stopAll()
	return s.startServerInstance(port, name, side)
}

// startServerInstance creates and starts a server endpoint without touching
// other endpoints or the auto-retry loop (used by manual start and the startup
// auto-start retry loop).
func (s *FlowService) startServerInstance(port int, name string, side string) (kvm.Status, error) {
	srv := kvm.NewServer(kvm.Config{
		Role:       kvm.RoleServer,
		Name:       name,
		ListenAddr: fmt.Sprintf(":%d", port),
		Side:       side,
	}, s.callbacks())

	s.mu.Lock()
	s.server = srv
	s.status = srv.Status()
	s.mu.Unlock()

	if err := srv.Start(); err != nil {
		return srv.Status(), err
	}
	return srv.Status(), nil
}

// StopServer stops server mode and disconnects any client.
func (s *FlowService) StopServer() kvm.Status {
	s.stopAll()
	st := kvm.Status{Role: kvm.RoleServer, State: kvm.StateStopped}
	s.mu.Lock()
	s.status = st
	s.mu.Unlock()
	emitEvent("flow:status", st)
	return st
}

// Connect connects to a server as the controlled machine (KVM client).
func (s *FlowService) Connect(addr string, name string) (kvm.Status, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return s.GetStatus(), fmt.Errorf("请填写服务端地址")
	}
	if strings.TrimSpace(name) == "" {
		name = kvm.DefaultName()
	}
	s.addLog("info", "正在连接服务端 %s ...", addr)
	st, err := s.connect(addr, name)
	if err != nil {
		s.addLog("error", "连接服务端失败: %v", err)
		return st, err
	}
	s.rememberConfig(func(c *AppConfig) {
		c.LastMode = kvm.RoleClient
		c.ServerAddr = addr
		c.Name = name
	})
	return st, nil
}

func (s *FlowService) connect(addr string, name string) (kvm.Status, error) {
	s.stopAll()

	cli := kvm.NewClient(kvm.Config{
		Role:       kvm.RoleClient,
		Name:       name,
		ServerAddr: addr,
	}, s.callbacks())
	cli.SetInputInjector(s.helperProxy)

	s.mu.Lock()
	s.client = cli
	s.status = cli.Status()
	s.mu.Unlock()

	if err := cli.Connect(); err != nil {
		return cli.Status(), err
	}
	return cli.Status(), nil
}

// InstallHelper launches an elevated copy of this program to install or
// repair the SYSTEM permission helper service (a UAC prompt is shown).
func (s *FlowService) InstallHelper() error {
	if err := helper.RelaunchElevated("--install-helper"); err != nil {
		return fmt.Errorf("启动权限助手安装程序失败: %w", err)
	}
	return nil
}

// Disconnect closes the client connection.
func (s *FlowService) Disconnect() kvm.Status {
	s.stopAll()
	st := kvm.Status{Role: kvm.RoleClient, State: kvm.StateStopped}
	s.mu.Lock()
	s.status = st
	s.mu.Unlock()
	emitEvent("flow:status", st)
	return st
}

// GetStatus returns the current endpoint status.
func (s *FlowService) GetStatus() kvm.Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

// GetLocalInfo returns local host information for the UI.
func (s *FlowService) GetLocalInfo() LocalInfo {
	w, h := kvm.LocalScreenSize()
	s.mu.Lock()
	dbPath := s.dbPath
	proxy := s.helperProxy
	s.mu.Unlock()
	helperConnected := proxy != nil && proxy.EnsureConnected()
	return LocalInfo{
		Name:            kvm.DefaultName(),
		IPs:             kvm.LocalIPs(),
		ScreenW:         w,
		ScreenH:         h,
		DefaultPort:     kvm.DefaultPort,
		RecvDir:         kvm.RecvDir(),
		Hotkey:          kvm.HotkeyLabel,
		DBPath:          dbPath,
		Version:         appVersion,
		HelperConnected: helperConnected,
	}
}
