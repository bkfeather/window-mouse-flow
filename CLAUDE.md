# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

> **语言约定：本项目的代码注释、日志、错误信息、界面文案、文档与提交信息统一使用中文。** 修改或新增代码时请保持中文注释与中文用户提示；不要无故改成英文。

## 项目概况

WindowMouseFlow 是一个 Windows 平台的 DeskFlow 风格工具：**键鼠跨屏共享（KVM）+ 剪贴板切屏同步 + 文件复制互传（懒传输）**。技术栈为 Go 1.26 + Wails v3.1.0 + Vue 3 / TypeScript / Vite，配置存 bbolt，安装包用 NSIS，权限助手是基于 Windows 服务的 SYSTEM worker。

- Go module 名仍是 Wails 模板默认的 `changeme`（`frontend/bindings/changeme/...` 也是这个名字），不要误以为是 `window-mouse-flow`。
- 实际仅支持 Windows：核心逻辑位于 `*_windows.go` 或带 `//go:build windows`，依赖 Win32 API / SendInput / 低级钩子 / COM。
- 只读背景与用户使用说明见 `README.md`；本文件侧重开发约定与跨文件架构。

## 常用命令

```bash
# 构建（不要用 go build ./...，build/ios 脚手架包会编译失败）
go build . ./internal/...

# 全量测试（不要用 go test ./...，原因同上；kvm 测试会短暂改写并恢复系统剪贴板）
go test . ./internal/... -count=1 -timeout 200s

# 单个测试 / 单个包
go test ./internal/kvm -run TestServerSessionClipboardAndFiles -v -count=1
go test ./internal/helper -run TestKeyForwardedMarker -v -count=1

# 可选实机联调（会打开真实资源管理器窗口、安装真实键盘钩子并注入 Ctrl+V）
KVM_LIVE_EXPLORER_TEST=1 go test ./internal/kvm -run TestLive -v -count=1

# 前端类型检查 + 构建（frontend/bindings 不入库，修改公开 Go 结构/服务方法后先生成绑定）
wails3 generate bindings -clean=true -ts -i ./...
cd frontend && npm run build        # vue-tsc && vite build

# 开发 / 生产构建 / NSIS 安装包
wails3 dev
wails3 build                         # bin/window-mouse-flow.exe
wails3 package                       # bin/window-mouse-flow-amd64-installer.exe
```

`go vet` 会对 Win32 标准调用里的 `uintptr → unsafe.Pointer` 转换给出 4 条 `possible misuse of unsafe.Pointer`，属已知预期，不是新引入的问题。

### 修改公开类型或服务方法后

- `FlowService` 方法或事件结构体（如 `internal/kvm.ClipboardEvent`、`TransferEvent`）被前端使用，字段变化后要运行 `wails3 generate bindings -clean=true -ts -i ./...`，否则 `vue-tsc` 找不到新字段（`frontend/bindings` 被 `.gitignore` 忽略）。
- 协议帧格式/消息字段变化时，修改 `internal/kvm/protocol.go` 并递增 `ProtocolVersion`。当前版本为 `3`（1.2.x 的 v1、1.3.x 的 v2 与本版 v3 不互通，发布说明里要提示两端同时升级）；v3 新增 `MsgClipboardImage`。`MaxFrameSize = 64 MiB` 用于容纳 4K 未压缩 `CF_DIB` 图片单帧。

### 版本号与发布

1. 同时修改 `build/config.yml` 的 `version` 与 `kvmservice.go` 的 `const appVersion`。
2. 运行 `wails3 update build-assets -name "window-mouse-flow" -binaryname "window-mouse-flow" -config build/config.yml -dir build`；若 `build/windows/info.json` 的语言 key 被写成 `0000`，改回 `0409`。
3. 跑测试后执行 `wails3 package`，把 `bin/window-mouse-flow.exe`、`bin/window-mouse-flow-amd64-installer.exe` 复制到仓库根目录并命名为 `window-mouse-flow-X.Y.Z.exe`、`window-mouse-flow-X.Y.Z-installer.exe`（`.gitignore` 忽略 `*.exe`，提交时需 `git add -f`）。
4. 分支与标签规则：`feature/dev` 为最新开发版；`main` 为最新线上版；`release/X.Y.Z` 包含源码与两个根目录 exe；在 release 提交上打 annotated tag `vX.Y.Z`。
5. `.github/workflows/release.yml` 在推送到 `main` 时自动取最新 `v*` 标签，从 `release/<version>` 分支取出两个 exe 创建/更新 GitHub Release，发布说明读取 `.github/release-notes/vX.Y.Z.md`；也支持 `workflow_dispatch` 输入 `tag`。**先推送 `release/X.Y.Z` 和标签，再推 `main`。**
6. 提交信息前缀沿用：`feat:`、`fix:`、`docs:`、`ci:`、`chore: 版本更新为 X.Y.Z`、`release: 提交 X.Y.Z 安装包与普通 exe`。

## 架构总览

### 根目录（Wails 应用与状态编排）

- `main.go`：Wails 应用入口（Name `WindowMouseFlow`）；先调用 `handleHelperArgs` 处理助手 CLI 模式，再创建主窗口（默认隐藏、关闭按钮只隐藏到托盘）、系统托盘（打开主界面 / 开机自启动 / 退出）与传输弹窗；`app.Quit` 才是真正退出。
- `kvmservice.go`：`FlowService` 是前后端唯一服务入口，负责：
  - 配置数据库读写与旧 `GoDeskFlow` 数据迁移、开机自启动（Wails `AutostartManager` + HKCU Run 值 `windowmouseflow`）；
  - 配置 `RunAsAdmin`（默认管理员方式启动）：`SetRunAsAdmin` 持久化。使用**最高权限计划任务**避免每次启动弹 UAC：任务名 `WindowMouseFlowElevated`（`internal/helper/admin_task_windows.go`，当前用户 SID、InteractiveToken、HighestAvailable、无触发器、AllowStartOnDemand），由 `--install-admin-task <sid>` 提权助手调用 `schtasks /Create /XML` 创建并 `schtasks /Run` 启动管理员实例。`main.go` 在 `svc.prepare()` 后若配置为真且 `!helper.IsElevated()`：先 `helper.RunAdminTask()`（普通权限对同用户任务执行 `schtasks /Run`，无 UAC）；失败才 `helper.RunElevatedAndWait("--install-admin-task " + sid)` 通过一次 UAC 重建任务并启动。启动成功时 `svc.stopAll()` + `svc.CloseForRelaunch()` 后退出旧进程；已提权时启动会刷新任务路径。托盘勾选时已提权则直接 `InstallAdminTask`，普通权限则 UAC 一次创建任务并重启；取消勾选尽量 `DeleteAdminTask`；NSIS 安装/卸载会删除该任务。若 ShellExecute 失败或用户取消 UAC 则继续普通权限运行；
  - 注意：活跃前台窗口若以管理员运行（如提升权限的 Snipaste 置顶图片窗口），Windows UIPI 会让普通权限进程的低级键鼠钩子收不到输入（无切屏日志、光标仍能移动），需开启「默认管理员方式启动」或让该窗口以普通权限运行；`helper.IsElevated()` 使用 `GetCurrentProcessToken().IsElevated()`；
  - 服务端/客户端实例生命周期、启动后无限重试自动连接与断线自动重连（`autoConnectClient` 监听 `Client.Done()`）；
  - 通过 `kvm.Callbacks` 把状态/日志/剪贴板/传输事件转为 Wails 事件（`flow:status`、`flow:log`、`flow:clipboard`、`flow:transfer`、`flow:config`），并驱动传输进度弹窗；
  - 把 `helper.NewProxy(kvm.LocalInjector())` 注入客户端（`cli.SetInputInjector`）；
  - **启动时调用 `helper.StartService()` 拉起权限助手，`ServiceShutdown` 时调用 `helper.StopService()` 停止服务并结束两个 SYSTEM worker。**
- `helpercli.go`：命令行模式分发：`--helper-service`、`--helper-worker`、`--helper-worker-secure`、`--install-helper`、`--install-helper-silent`、`--uninstall-helper`。
- `transferpopup.go`：独立的置顶无边框 Wails 窗口 `transfer-popup`（前端通过 `?view=transfer-popup` 路由到 `TransferPopup.vue`），负责定位到主屏工作区右下角、显示/自动隐藏与焦点恢复。

### `internal/kvm`（协议、输入、剪贴板、文件）

- `protocol.go`：`[type:1][len:4 BE][payload]` 帧协议与 `Conn`（并发安全写帧）；消息类型包括输入、剪贴板、文件清单/拉取/分块与 `MsgClipboardRequest`。
- 角色：`server.go` 是主控端，拥有物理键鼠；`client.go` 是被控端，使用 `InputInjector` 注入键鼠（默认 `LocalInjector()`，FlowService 会替换为 `helper.Proxy`）。
- `input_windows.go`：`WH_MOUSE_LL` / `WH_KEYBOARD_LL` 低级钩子运行在锁定 OS 线程的消息循环；`SetCursorPos` 回中锚点实现相对位移；`Ctrl+Alt+F12` 紧急切回。`inject_windows.go` 定义 `InputInjector` 与默认 SendInput 注入。
- **按键来源标记不变量**：`extraInfoForwarded = 0x4B564D01` 在被控端钩子 `pasteManager.handleClientKey` 中用于识别“主控端转发的用户输入”；`internal/helper/inject_windows.go` 中有一个同名常量必须保持一致（`TestKeyForwardedMarker` 锁定）。`extraInfoSynthetic = 0x4B564D02` 是程序自己合成的 Ctrl+V。
- **剪贴板同步是切屏触发的（`clipboard_sync.go`）**：
  - 切屏边界滞回：`switchEdgeMargin = 2`，进入远端时虚拟光标落在远端屏幕边缘内侧 2px，`leaveRemote` 后本机光标也落在边缘内侧 2px（切换后不弹远；`input_test.go` 覆盖）；光标贴在边缘时 `dx == 0`（沿边缘上下滑动）也会触发切屏：左侧条件 `x <= left && dx <= 0`，右侧 `x >= right-1 && dx >= 0`；
  - 两边各自保留独立剪贴板，本地复制不再实时跨屏发送；
  - 服务端 `enterRemote` 调 `handoffClipboardToClient()` 推送本机剪贴板；`leaveRemote` 调 `requestClientClipboard()` 发送 `MsgClipboardRequest`，被控端 `handoffClipboardToServer()` 回传当前剪贴板；
  - 文本直接 `SetText`；图片走 `MsgClipboardImage`（`pushClipboard` → `encodeClipboardImage`，负载 `[format:1][copiedAt:int64 LE 毫秒][data]`），接收端 `ClipboardWatcher.SetImage` 写回剪贴板；文件只调用 `fileHub.Announce(paths, copiedAt)` 发清单；空白/不支持格式直接跳过，不覆盖目标端；远端待粘贴文件清单（`pasteManager.HasPending()`）在切屏时跳过，避免误清空来源端；
  - `ClipboardWatcher`（`clipboard_windows.go`）每 250ms 轮询 `GetClipboardSequenceNumber`，自身 `SetText/SetFiles/Clear` 会更新 `lastSeq` 防止回环；`LastChange()` 记录最近一次检测/写入时间，作为“复制时间”的近似值；
  - `clipSyncState` 跟踪本端 `ownFP/ownAt` 与已知对端 `peerFP`，内容指纹相同则跳过同步（日志“跳过重复同步”），因此快速来回切屏不会重复复制；图片指纹对图片字节做 SHA-256（忽略格式标签，避免 CF_DIB/CF_DIBV5 或 PNG 写入的多格式导致重复同步）；`ClipboardText` 负载为 JSON `{text, copiedAt}`，`FilesOffer` 带可选 `copiedAt`，界面显示“复制于 HH:MM:SS”；
  - 切屏交接与收到的剪贴板帧应用必须走每会话的串行 `clipWorker`：`submitClip` 提交切屏任务（进行中只保留最新方向），`submitClipApply` 提交 readLoop 收到的文本/图片/清空/文件清单应用任务（FIFO 不合并）。网络 readLoop 只入队、不直接执行 SetImage/SetText 等，避免阻塞鼠标帧处理（`TestClipWorkerSerializesAndCoalesces` 锁定串行/合并行为）；禁止改回 `go s.handoffClipboardToClient()` 这类并发 goroutine 或 readLoop 内同步应用剪贴板的写法；底层 Win32 剪贴板读写由 `ClipboardWatcher.mu` 互斥；
  - `onLocalClipboard` 只清理待粘贴远端清单，并且仅当内容指纹变化时才 `hub.ClearOffers()`（重复复制相同文件保留已有清单）。
- **图片剪贴板（`clipboard_windows.go`）**：读取优先级 文件列表 `CF_HDROP` > 非空文本 `CF_UNICODETEXT` > 图片（注册格式 `image/png`（企微/Chromium）与 `PNG`（Snipaste/截图工具） > `CF_DIB` > `CF_DIBV5`）；图片字节按原始格式传输，接收端 `setClipboardImagePreparedLocked` 写入 `PNG` + `image/png` + 32 位 bottom-up `CF_DIB`（PNG 转 DIB 的 `pngToDIB` 在 `SetImage` 中、打开剪贴板之前完成，避免长时间占用系统剪贴板）；`clipboardImageHeaderLen = 9`、单张图上限 `maxClipboardImageBytes = MaxFrameSize - 16`；`ClipboardEvent.Kind` 可为 `text|files|image`；
- **文件懒传输**：复制时 `fileHub.Announce` 只发相对路径+大小元数据；接收端 `pasteManager.OnOffer` 登记 pending 并清空本机剪贴板；用户按 `Ctrl+V`（服务端本地由钩子 `handleKey` 拦截，被控端由 `handleClientKey` 接受转发按键）才发 `MsgFilePull`，`fileHub.Serve` 流式发送。资源管理器目标文件夹通过 `explorer_windows.go` 的 `Shell.Application` COM 解析后直接写入（重名自动 `名称 (2).ext`）；其他程序回退到 `%TEMP%\WindowMouseFlow\recv\<id>` 再 `SetFiles` + 合成粘贴。测试通过 `*_fn` 变量桩替换钩子/注入/资源管理器查询。
- `transfer.go`：`fileHub`、`fileReceiver`、`collectFiles`、`sanitizeRelPath`（拒绝绝对路径/盘符/`..`）、`clipboardSummary`/`clipboardSummaryAt`；`types.go`：`Config`、`Status`、`ClipboardEvent`、`TransferEvent`、`Callbacks` 等。

### `internal/helper`（权限助手：控制 UAC / 安全桌面）

- Windows 服务 `WindowMouseFlowHelper`（LocalSystem、自动启动）；安装/卸载时也会清理旧版 `GoDeskFlowHelper`。`InstallService` 通过 `sc.exe sdset` 设置服务 SDDL，允许交互用户（IU/SU）启停，因此普通权限 GUI 可在启动/退出时调用 `helper.StartService`/`StopService`。
- 服务在活动控制台会话用 winlogon 的 SYSTEM 令牌启动两个 worker 进程：`--helper-worker` 创建在 `winsta0\default`，`--helper-worker-secure` 创建在 `WinSta0\Winlogon`。
  - 默认桌面 worker 监听 `\\.\pipe\windowmouseflow-helper`（SDDL 仅 SY/BA/AU，拒绝远程客户端），每次注入前用 `OpenInputDesktop`/`GetUserObjectInformation` 判断当前输入桌面；若为 `Winlogon` 就把帧转发到安全桌面 worker 的管道 `\\.\pipe\windowmouseflow-helper-secure`，否则本地 `SendInput`。
  - 历史上用 `SetThreadDesktop` 切换桌面会返回 `ERROR_BUSY 170`，所以采用独立进程 `lpDesktop` 方案，不要改回进程内切换。
- 助手 worker 的 `keyInputOf` 必须保留 `dwExtraInfo: extraInfoForwarded`（否则转发的 Ctrl+V 无法触发文件粘贴，见 1.2.3 修复）。
- 诊断日志：`%ProgramData%\WindowMouseFlow\helper.log`。本机开发终端通常非管理员，无法直接安装/重启服务，实际验证需用户运行安装包或通过界面「安装/修复」提权。

### `internal/configdb`（本地配置数据库）

- bbolt 数据库默认 `%APPDATA%\WindowMouseFlow\lconf\conf.mdb`，bucket `windowmouseflow`，记录 `app-config.mcnf`（JSON `AppConfig`）。
- 旧版数据迁移：读取 `%APPDATA%\GoDeskFlow\lconf\conf.mdb` 的 `godeskflow` bucket（只读打开 `OpenReadOnly`）后写入新库。
- `WINDOWMOUSEFLOW_DB` 环境变量可覆盖数据库路径；测试使用独立临时库。

### 前端（`frontend/`）

- Vue 3 + TypeScript + Vite；`src/App.vue` 按 `?view=transfer-popup` 决定渲染 `TransferPopup.vue` 还是 `MainPanel.vue`。
- `MainPanel.vue`：主界面；订阅 `flow:status`/`flow:log`/`flow:clipboard`/`flow:transfer`/`flow:config`；配置改动防抖 400ms 调用 `GetConfig`/`SaveConfig` 落库；日志历史通过 `GetLogs` 补齐。
- `TransferPopup.vue`：文件传输进度弹窗，事件 + `GetTransfers` 快照 + 忙碌时轮询兜底。
- 公开 Go 类型文件：`frontend/bindings/changeme/...`（生成产物，勿手改；改动 Go 结构后重新 `wails3 generate bindings`）。
- 深色主题样式在 `frontend/public/style.css`，图标在 `frontend/public/favicon.svg` 与 `build/`。

### 构建与打包脚本（`build/`）

- `build/config.yml`：产品名 `WindowMouseFlow`、版本号、描述信息。
- `build/windows/nsis/project.nsi`：**脚本中的字符串/注释必须保持 ASCII**（含中文会导致 makensis 报 `Bad text encoding`）。安装流程：结束运行中的 `window-mouse-flow.exe` → 仅在注册表存在 `ImagePath` 时 `sc stop/delete` 助手服务（避免 1060 报错，并清理旧 `GoDeskFlowHelper`）→ 复制文件 → 运行 `--install-helper-silent` → 创建快捷方式 → 写入 HKCU Run `windowmouseflow` 并删除旧 `godeskflow`；卸载做对应清理。
- 图标：`build/appicon.source.html`（印象派朝霞 Canvas 绘制源）→ `build/appicon.png`；`build/windows/icon.ico`、`build/darwin/icons.icns` 由 `wails3 generate icons` 生成。

## 注意事项

- 测试中 `internal/kvm` 的剪贴板用例会操作真实系统剪贴板并在结束时恢复；不要并行运行多个会改剪贴板的测试。会话级测试通过 `startInputHooksFn`、`inject*Fn`、`explorerFolderFn` 等桩避免真实安装钩子/注入。
- 被控端注入链路的 `dwExtraInfo` 标记（`0x4B564D01`）是跨机粘贴文件的关键；修改 `internal/helper` 或 `internal/kvm` 的键盘注入时务必保持两端一致。
- 待粘贴远端文件清单 pending 期间本机剪贴板会被清空；切屏回调不要把它当空剪贴板传播出去。
- 安装包/服务名注册表项：`WindowMouseFlowHelper`（旧 `GoDeskFlowHelper`）、自启动值 `windowmouseflow`（旧 `godeskflow`）、数据库目录 `WindowMouseFlow`（旧 `GoDeskFlow`）；重命名相关逻辑时保持旧版清理。
