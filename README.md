# WindowMouseFlow

用 Go + Wails3 编写的 Windows 版 DeskFlow 风格工具：**键鼠跨屏共享（KVM）+ 剪贴板（文本/图片/文件）切屏同步 + 文件复制互传（粘贴时才传输）**。

两台 Windows 电脑在同一局域网内，一台作为「主控端（服务端）」连接物理键鼠，另一台作为「被控端（客户端）」。
鼠标移到主控端屏幕边缘即可跨屏控制被控端；两边复制的文本、图片、文件在切换屏幕时互传。

## 功能

- **键鼠共享（KVM）**
  - 主控端用 `WH_MOUSE_LL` / `WH_KEYBOARD_LL` 低级钩子捕获键鼠，跨屏后屏蔽本地输入并转发给被控端
  - 光标到达屏幕边缘（右侧或左侧，可在界面选择）自动进入 / 离开被控端；支持多显示器虚拟桌面边界
  - 切屏滞回：进入远端后被控端光标落在屏幕内侧 2px，返回本机后本机光标也落在边缘内侧 2px（切换后不弹远；同时贴边上下滑动也能触发切屏）
  - 被控端通过 `SendInput` 注入绝对坐标鼠标移动、按键、滚轮（含横向滚轮）与键盘事件
  - 紧急切回本机：主控端在被控状态下按 `Ctrl+Alt+F12`
- **权限助手（UAC 安全桌面 / 管理员窗口可被控）**
  - 背景：普通用户进程的 `SendInput` 受 UIPI 限制无法向管理员窗口注入输入，且 UAC「权限获取」弹窗、锁屏界面运行在独立的 `Winlogon` 安全桌面，跨桌面无法注入
  - 方案：安装 `WindowMouseFlowHelper` Windows 服务（LocalSystem，自动启动）：
    1. 服务通过 `WTSGetActiveConsoleSessionId` 找到当前控制台会话，打开该会话的 `winlogon.exe` 并复制其 SYSTEM 令牌
    2. 服务用 `CreateProcessAsUserW` 以 SYSTEM 身份启动两个 worker 进程（用户会话内）：
       - `--helper-worker`：`lpDesktop = winsta0\default`，负责普通桌面 / 管理员窗口（SYSTEM 完整性级别绕过 UIPI）
       - `--helper-worker-secure`：`lpDesktop = WinSta0\Winlogon`，进程初始线程天生属于安全桌面，专门负责 UAC 弹窗 / 锁屏界面注入
       （不让 Go 线程用 `SetThreadDesktop` 切换桌面：实测在 Go 运行时线程上会返回 `ERROR_BUSY 170`，采用 Deskflow / TigerVNC 同款的「每个桌面一个专属执行体」做法更可靠）
    3. default worker 监听命名管道 `\\.\pipe\windowmouseflow-helper`，注入前用 `OpenInputDesktop` / `GetUserObjectInformation` 判断当前输入桌面：是 `Winlogon` 就把帧转发到安全桌面 worker 的管道 `\\.\pipe\windowmouseflow-helper-secure`，否则本进程 `SendInput`；两个 worker 由服务守护，退出或切换会话自动重启
    4. 被控端 GUI 客户端把收到的键鼠事件经命名管道转发给助手注入；助手未安装/不可达时回退为原进程内 `SendInput`（普通窗口仍可控制）
  - machine 范围的 NSIS 安装包会自动安装并启动该服务（升级前先停止删除旧服务），卸载时停止并删除服务；用户态安装或在界面「本机信息 → 权限助手 → 安装/修复」可弹出 UAC 提权安装，也可命令行执行 `window-mouse-flow.exe --install-helper` / `--uninstall-helper`
  - 界面「权限助手」一栏显示状态（已连接 · 可控制 UAC 弹窗与管理员窗口 / 未连接 · 仅能控制普通窗口）；诊断日志：`%ProgramData%\WindowMouseFlow\helper.log`
  - 进程生命周期：程序启动时自动拉起 `WindowMouseFlowHelper` 服务（服务 SDDL 允许交互用户启停，无需提权），**退出程序时停止该服务，服务会同时结束 default / secure 两个 SYSTEM worker 子进程**，关闭后不残留 `window-mouse-flow.exe` 进程；安装包安装/卸载前会先结束正在运行的程序与助手进程
- **剪贴板同步（切屏时交接）**
  - 两块屏幕各自保留独立剪贴板：复制内容先留在本机，不会实时覆盖另一端的剪贴板
  - 鼠标切换屏幕时，把原屏幕当前剪贴板复制到新屏幕：文本（`CF_UNICODETEXT`）与图片（`PNG` / `CF_DIB` / `CF_DIBV5`）直接写入；文件/文件夹只同步清单（`FilesOffer`），在新屏幕按 `Ctrl+V` 时才拉取内容
  - 图片剪贴板：优先读取注册格式 `image/png`（企微/Chromium 系应用）与 `PNG`（Snipaste、截图工具），其次 `CF_DIB`、`CF_DIBV5`；接收端写入 `PNG` + `image/png` + 32 位 `CF_DIB`（PNG 在打开剪贴板前先解码为 DIB，不长时间占用剪贴板），兼容只识别 DIB 的聊天/绘图程序；单张图片随切屏整帧传输，协议帧上限 64 MiB（可容纳 4K 未压缩 DIB）
  - 服务端记录本地剪贴板的复制时间（`GetClipboardSequenceNumber` 轮询观测时间）与内容指纹；被控端回传时也携带原复制时间；界面剪贴板记录显示「复制于 HH:MM:SS」
  - 去重：如果目标屏幕已经持有相同内容（内容指纹一致），切屏时跳过同步并记录日志；鼠标来回快速切换不会重复复制同一份剪贴板
  - 串行执行：切屏触发的剪贴板交接与收到的剪贴板帧（文本/图片/文件清单）应用都由每会话一个 `clipWorker` 串行队列执行，同一时间只做一次剪贴板操作（底层 Win32 剪贴板读写另由 `ClipboardWatcher` 互斥锁保护）；网络 readLoop 只负责分发，不因图片解码/写剪贴板阻塞键鼠帧处理；如果当前操作尚未结束又发生切屏，会等待它完成后按最新切屏方向从旧屏幕同步到当前屏幕——无限次来回切屏也只是串行执行，中间方向自动合并，不并发、不积压过期任务
  - 通过 `GetClipboardSequenceNumber` 轮询监视剪贴板，程序写入剪贴板时更新序号，避免回环；空白或不支持的剪贴板格式（仅支持 PNG / CF_DIB / CF_DIBV5 图片）不会覆盖目标屏幕剪贴板
- **本地配置数据库（bbolt，参考 go-voice-master）**
  - 使用纯 Go 的 bbolt 内嵌库把配置保存到 `%APPDATA%\WindowMouseFlow\lconf\conf.mdb`（目录/文件名/结构与 go-voice-master 的 `lconf/conf.mdb` 一致：bucket = group，记录名 = key + `.mcnf`，value = JSON，事务原子落盘）
  - 记录内容：本机名称、监听端口、被控端屏幕位置、服务端地址、开机自启动、启动后自动连接、默认管理员方式启动、上次成功使用的模式
  - 界面中的配置修改自动保存（防抖 400ms），启动时从数据库恢复；连续复制操作与启动自动连接写入的"上次模式"也落库
- **开机自启动（安装包 + 程序内开关）**
  - NSIS 安装包安装时写入当前用户 `HKCU\Software\Microsoft\Windows\CurrentVersion\Run` 下的 `windowmouseflow` 项，卸载时若仍指向安装目录则删除
  - 程序内「启动设置 → 开机自启动」开关与托盘菜单的「开机自启动」复选框通过 Wails `AutostartManager` 读写同一注册表项；首次运行无数据库记录时以注册表实际状态为准
- **启动后自动连接**
  - 启动时若勾选了「启动后自动连接」且存在上次成功使用的模式，会自动按上次配置执行：上次是主控端则直接用保存的端口/屏幕位置开始监听；上次是被控端则自动连接保存的服务端地址
  - 被控端自动连接会**一直按配置重试**（每 3 秒一次，不设次数上限）：连上之后如果连接断开还会自动重连；只有点击「断开连接」、切换模式或关闭「启动后自动连接」才会停止
  - 主控端自动启动监听失败时同样每 3 秒持续重试（例如端口暂时被占用），日志做限流（首次、错误变化、之后每 10 次记录一次）
  - 启动阶段产生的日志会缓存在后端，界面打开后通过 `GetLogs` 补齐显示
- **系统托盘（参考 go-app-daemon）**
  - 程序启动后主窗口默认隐藏，只驻留在系统托盘（配合开机自启动在后台静默运行）
  - 左键单击托盘图标显示/隐藏主界面；右键菜单：打开主界面 / 开机自启动（勾选同步配置数据库）/ 默认管理员方式启动 / 退出
  - **默认管理员方式启动**：用于前台窗口以管理员运行时（如提升权限的 Snipaste 置顶图片窗口），Windows UIPI 会阻止普通权限进程的低级键鼠钩子接收输入。勾选时通过一次 UAC 提权创建最高权限计划任务 `WindowMouseFlowElevated` 并立即启动管理员实例（取消 UAC 会回滚为未勾选）；之后每次启动（包括开机自启动拉起）优先通过 `schtasks /Run` 触发该任务，由任务计划程序直接以管理员身份启动，**不再每次弹 UAC**；若任务丢失会自动通过一次 UAC 重建；取消勾选会删除该任务，下次启动恢复普通权限
  - 点击主窗口关闭按钮只隐藏到托盘，不退出；真正退出走托盘菜单「退出」
- **文件复制互传（懒传输：复制只发清单，粘贴才传内容）**
  - 在一端复制文件 / 文件夹（资源管理器 `Ctrl+C`）时**只发送文件清单**（相对路径 + 大小，`FilesOffer`），不传输任何文件内容
  - 接收端收到清单后只登记为「待粘贴」并清空本机剪贴板，界面显示待粘贴提示
  - 在接收端按 `Ctrl+V` 时才向对端发送 `FilePull` 拉取内容：
    - **资源管理器窗口内**：通过 `Shell.Application` COM 枚举取得当前窗口显示的文件夹，文件分块（64 KiB）**直接写入该文件夹**（不落临时目录，也不覆盖同名文件——重名自动改名为 `名称 (2).扩展名`，与资源管理器一致）
    - **其他程序内**（邮件附件、聊天窗口等）：先下载到 `%TEMP%\WindowMouseFlow\recv\<批次号>\`，再把文件写入剪贴板并向原前台窗口重放 `Ctrl+V` 完成粘贴；若前台窗口已切换则提示手动粘贴
  - 粘贴触发由低级键盘钩子拦截 `Ctrl+V` 实现：主控端处于跨屏（远程）状态时按下的 `Ctrl+V` 会转发到被控端并在被控端同样触发（注入事件用 `dwExtraInfo` 标记区分「转发的用户输入」与「程序自身合成的粘贴」）
  - 文件清单在源端剪贴板内容发生变化前保持有效，可多次粘贴到不同文件夹；源文件已被删除时对端返回 `FilesAbort`，接收端清理未完成的文件并提示
  - 接收端校验相对路径，拒绝 `..`、绝对路径、盘符等越界路径
- **文件传输进度弹窗**
  - 每次跨桌面复制 / 传输文件时自动弹出置顶小窗口（主屏工作区右下角、不抢前台焦点、不占任务栏），显示方向、状态、当前文件、文件序号、进度条、已传输/总大小与实时速度
  - 状态跟随传输事件：复制后待粘贴（0%，4 秒后自动收起）→ 传输中（进度条 / 速度实时刷新）→ 完成（100%，4 秒后自动收起）或失败（显示原因，8 秒后收起）；取消时立即收起
  - 弹窗右上角「×」可手动关闭；窗口常驻隐藏、随程序启动预创建，复用时立即显示
  - 与主界面共用 `flow:transfer` 事件；弹窗通过 `GetTransfers` 快照 + 兜底轮询同步，隐藏期间漏事件也能恢复

## 使用

1. 两台电脑都启动程序：`wails3 dev`（开发）、`wails3 build` 后运行 `bin/window-mouse-flow.exe`，或安装 `wails3 package` 生成的 `bin/window-mouse-flow-amd64-installer.exe`
1. 程序启动后默认在系统托盘：左键单击托盘图标（或右键 →「打开主界面」）打开控制面板
2. **主控机**：选择「主控端 · 服务端」，设置监听端口（默认 `24800`）、被控端屏幕位于本机右侧还是左侧，点击「启动服务端」
3. **被控机**：选择「被控端 · 客户端」，填写主控机显示的地址（如 `192.168.1.10:24800`），点击「连接服务端」
4. 连接成功后：
   - 把主控机鼠标移到对应屏幕边缘即可跨屏操作被控机；从被控机屏幕另一侧移出即切回主控机（或按 `Ctrl+Alt+F12`）
   - 任意一端复制文本/文件后，把鼠标切到另一端：原屏幕当前剪贴板会自动复制到新屏幕（文本直接可粘贴；文件只发清单，不会立即传输）；两边内容相同则自动跳过，不重复复制
   - 在目标端资源管理器按 `Ctrl+V`，文件才会直接下载到当前文件夹（重名自动改名）；在其他程序里按 `Ctrl+V` 会先下载到临时目录并放入剪贴板后自动粘贴
5. Windows 防火墙首次弹窗时允许程序通过「专用网络」

> 注意：切屏剪贴板同步只在连接期间工作；每次鼠标切换屏幕时会把原屏幕当前剪贴板带到新屏幕（未变化/相同内容会跳过重复同步）。
> 文件粘贴目前仅通过 `Ctrl+V` 触发（此时剪贴板由程序接管，资源管理器右键菜单的「粘贴」不可用）。
> 安装包默认设置开机自启动（写入当前用户启动项）；安装后可在程序界面「启动设置」或托盘右键菜单中关闭。

## 项目结构

```
main.go                         Wails 应用入口，注册 FlowService 与事件类型
kvmservice.go                   Wails 绑定服务：StartServer / StopServer / Connect / Disconnect ...
internal/kvm/
  protocol.go                   帧协议（类型 + 长度 + 载荷）、消息编解码
  types.go                      Status / 事件 / 配置 / 工具函数
  clipboard_windows.go          Win32 剪贴板读写（文本、CF_HDROP、PNG/CF_DIB/CF_DIBV5 图片）、轮询监视与复制时间记录
  clipboard_sync.go             切屏剪贴板交接、内容指纹/复制时间去重、ClipboardRequest 处理
  input_windows.go              低级键鼠钩子、SendInput 注入、光标与屏幕信息
  explorer_windows.go           通过 Shell.Application COM 获取资源管理器窗口当前文件夹
  server.go                     服务端会话：握手、边缘切换状态机、输入转发、剪贴板与文件调度
  client.go                     客户端会话：握手、输入注入、剪贴板与文件调度
  transfer.go                   文件清单广播（fileHub）、拉取式分块发送与接收（fileReceiver）
  paste.go                      待粘贴清单管理、Ctrl+V 拦截与粘贴执行（直写文件夹 / 临时目录回退）
  *_test.go                     协议、剪贴板、文件拉取、服务端/客户端会话、输入状态机、粘贴按键测试
internal/configdb/              bbolt 本地配置数据库（lconf/conf.mdb，参考 go-voice-master）
internal/helper/                权限助手：Windows 服务、SYSTEM worker、桌面切换注入、命名管道 IPC
frontend/                       Vue3 控制面板界面 + 生成的 Wails 绑定
build/windows/nsis/project.nsi  NSIS 安装包脚本（含安装写入/卸载清理开机自启动项）
```

## 协议概要

TCP 端口默认 `24800`，协议版本 `3`（1.2.x 的 v1、1.3.x 的 v2 与本版 v3 不互通，两端需同时升级）。每帧格式：`[type:1][length:4 大端][payload]`。

| 类型 | 说明 |
| --- | --- |
| `Handshake` | 连接后交换：版本、名称、角色、主屏分辨率 |
| `MouseAbs` | 归一化坐标 `0..65535` 的绝对鼠标移动 |
| `MouseButton` | 鼠标按键按下/抬起（左/右/中/X1/X2） |
| `MouseWheel` | 垂直 / 横向滚轮增量 |
| `Key` | 虚拟键码、扫描码、扩展位、按下/抬起 |
| `ClipboardText` | 剪贴板文本 JSON `{text, copiedAt}`（`copiedAt` 为源端复制时间，Unix 毫秒） |
| `ClipboardClear` | 剪贴板变为空 / 不同步的格式 |
| `ClipboardRequest` | 服务端 → 被控端：鼠标离开被控端屏幕，请求回传被控端当前剪贴板 |
| `ClipboardImage` | 剪贴板图片：`[format:1][copiedAt:int64 LE 毫秒][图片数据]`，format：1=CF_DIB、2=CF_DIBV5、3=PNG |
| `FilesOffer` | 文件清单（仅元数据：相对路径 + 大小 + 可选 `copiedAt`），切屏同步时发送 |
| `FilePull` | 粘贴时发送：请求对端发送指定批次的内容 |
| `FileStart` / `FileData` / `FileEnd` / `FilesDone` | 拉取响应：文件分块流 |
| `FilesAbort` | 对端无法提供该批次（源文件被删除 / 清单过期） |

## 开发与测试

```bash
go test . ./internal/... -count=1   # 配置数据库 / 服务配置 / kvm 全部测试（kvm 测试会短暂改写并恢复系统剪贴板）
wails3 dev                          # 开发模式
wails3 build                        # 生产构建 -> bin/window-mouse-flow.exe
wails3 package                      # 构建并生成 NSIS 安装包 -> bin/window-mouse-flow-amd64-installer.exe
wails3 generate bindings -clean=true -ts -i ./...   # 修改公开服务方法/事件字段后重新生成前端绑定
```

会话级测试通过替换钩子、输入注入与资源管理器文件夹查询函数桩，不会在测试期间安装真实键盘鼠标钩子或注入输入。

可用 `WINDOWMOUSEFLOW_DB` 环境变量覆盖本地配置数据库路径（默认 `%APPDATA%\WindowMouseFlow\lconf\conf.mdb`），便于测试或同一台机器并行运行多个实例。

可选的实机联调测试（会短暂弹出并关闭一个资源管理器窗口、安装真实键盘钩子并注入一次 Ctrl+V）：

```bash
KVM_LIVE_EXPLORER_TEST=1 go test ./internal/kvm/ -run TestLive -v -count=1
```

- `TestLiveExplorerFolderLookup`：验证通过 `Shell.Application` 解析资源管理器当前文件夹
- `TestLivePasteDirectToExplorer`：验证「待粘贴清单 + Ctrl+V 拦截 + 拉取文件 + 直接写入资源管理器当前文件夹」全链路

## 已知限制

- 仅支持 Windows（`*_windows.go`），且假设 64 位进程（`INPUT` 结构布局在 `init` 中校验）
- 仅支持一个被控端，且按主显示器 / 虚拟桌面左右边缘切换，不支持上下边缘与多被控端拓扑
- 图片剪贴板支持 PNG（注册格式）/ `CF_DIB` / `CF_DIBV5`；仅提供 `CF_BITMAP`（HBITMAP）的旧程序暂不同步
- 文件粘贴需在接收端按 `Ctrl+V` 触发；资源管理器右键菜单粘贴与拖放不支持
- 粘贴到「此电脑 / 快速访问 / 回收站」等非文件系统路径的资源管理器窗口时无法解析目标文件夹，会退回「临时目录 + 剪贴板 + 重放 Ctrl+V」方式
- 相对鼠标移动依赖主控端每帧回中（warp anchor）的方式累积位移，在高 DPI 缩放不一致的两台机器间按比例映射
- 权限助手未覆盖 `Ctrl+Alt+Del`（Secure Attention Sequence 需 `SendSAS`，仅 UIAccess 进程可调用）；UAC 弹窗、锁屏/登录界面的鼠标键盘可通过 Winlogon 桌面注入
- 权限助手服务的命名管道允许本机已认证用户连接（同用户进程可借此向安全桌面注入输入，属此类 SYSTEM 助手方案的固有限制；管道已拒绝远程客户端）
- 用户态（`INSTALL_SCOPE=user`）安装包不会注册服务，需要管理员权限时可在界面里点「安装/修复」提权安装
- 开机自启动写入的是当前用户（HKCU）启动项：默认的 machine 范围安装包在管理员账户下安装时，该项属于执行安装的账户
- 配置数据库位于 `%APPDATA%\WindowMouseFlow\lconf\conf.mdb`（每用户一份）；bbolt 有文件锁，同时运行两个实例时后启动的实例无法打开数据库（仍可正常使用，但配置不会持久化）
- `go vet` 会对 Win32 `uintptr → unsafe.Pointer` 的标准系统调用转换给出 4 条 `possible misuse of unsafe.Pointer` 提示，属预期用法

## 开源协议

本项目采用 [MIT License](LICENSE) 开源，可自由使用、修改、分发与商用，但须保留版权与许可声明，软件按「原样」提供、不附带任何担保。
