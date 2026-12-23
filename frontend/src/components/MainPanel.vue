<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { Events } from '@wailsio/runtime'
import { FlowService } from '../../bindings/changeme'
import type { AppConfig, LocalInfo } from '../../bindings/changeme'
import type {
  ClipboardEvent as ClipEvent,
  LogEvent,
  Status,
  TransferEvent,
} from '../../bindings/changeme/internal/kvm'

interface LogItem extends LogEvent {
  id: number
}
interface ClipItem extends ClipEvent {
  id: number
}
interface TransferItem extends TransferEvent {
  key: string
}

const IDLE_STATUS: Status = {
  role: '',
  state: 'stopped',
  peerName: '',
  peerAddr: '',
  localAddr: '',
  listenAddr: '',
  serverAddr: '',
  side: 'right',
  remoteActive: false,
  message: '',
}

const status = ref<Status>({ ...IDLE_STATUS })
const info = ref<LocalInfo | null>(null)
const logs = ref<LogItem[]>([])
const clipEvents = ref<ClipItem[]>([])
const transfers = ref<TransferItem[]>([])

// Form state (persisted in the local bbolt config database via FlowService).
const name = ref('')
const port = ref(24800)
const side = ref<'right' | 'left'>('right')
const addr = ref('')
const autoStart = ref(false)
const autoConnect = ref(true)
const runAsAdmin = ref(false)
const lastMode = ref('')
const busy = ref(false)

// Config save state.
const configLoaded = ref(false)
const saveState = ref<'idle' | 'saving' | 'saved' | 'error'>('idle')
const saveError = ref('')
let suppressSave = false
let saveTimer: ReturnType<typeof setTimeout> | undefined

const lastModeLabel = computed(() => {
  if (lastMode.value === 'server') return '主控端（服务端）'
  if (lastMode.value === 'client') return '被控端（客户端）'
  return '尚未使用'
})

async function applyConfig(cfg: AppConfig) {
  suppressSave = true
  name.value = cfg.name
  port.value = cfg.port
  side.value = cfg.side === 'left' ? 'left' : 'right'
  addr.value = cfg.serverAddr
  autoStart.value = cfg.autoStart
  autoConnect.value = cfg.autoConnect
  runAsAdmin.value = cfg.runAsAdmin
  lastMode.value = cfg.lastMode
  // Let the watchers flush while saving is suppressed.
  await nextTick()
  suppressSave = false
}

async function persistConfig() {
  if (!configLoaded.value || suppressSave) return
  saveState.value = 'saving'
  try {
    const saved = await FlowService.SaveConfig({
      name: name.value,
      port: Number(port.value) || 0,
      side: side.value,
      serverAddr: addr.value,
      autoStart: autoStart.value,
      autoConnect: autoConnect.value,
      runAsAdmin: runAsAdmin.value,
      lastMode: lastMode.value,
    })
    saveError.value = ''
    saveState.value = 'saved'
    if (saved.name !== name.value || saved.lastMode !== lastMode.value) {
      suppressSave = true
      name.value = saved.name
      lastMode.value = saved.lastMode
      await nextTick()
      suppressSave = false
    }
  } catch (e) {
    saveError.value = errText(e)
    saveState.value = 'error'
    addLog('error', `保存配置失败：${saveError.value}`)
    // Revert the form to the persisted configuration.
    try {
      await applyConfig(await FlowService.GetConfig())
    } catch {
      /* ignore */
    }
  }
}

watch([name, port, side, addr, autoStart, autoConnect], () => {
  if (!configLoaded.value || suppressSave) return
  if (saveTimer) clearTimeout(saveTimer)
  saveTimer = setTimeout(() => {
    void persistConfig()
  }, 400)
})

let uid = 0
let offs: Array<() => void> = []

const serverActive = computed(
  () =>
    status.value.role === 'server' &&
    (status.value.state === 'listening' || status.value.state === 'connected'),
)
const clientActive = computed(
  () =>
    status.value.role === 'client' &&
    (status.value.state === 'connected' || status.value.state === 'connecting'),
)

const statusTone = computed<'ok' | 'warn' | 'err' | 'idle'>(() => {
  switch (status.value.state) {
    case 'connected':
      return 'ok'
    case 'listening':
    case 'connecting':
      return 'warn'
    case 'error':
      return 'err'
    default:
      return 'idle'
  }
})

const statusTitle = computed(() => {
  const st = status.value
  if (st.role === 'server') {
    switch (st.state) {
      case 'connected':
        return `已连接被控端 ${st.peerName}`
      case 'listening':
        return '等待被控端连接'
      case 'error':
        return '服务端启动失败'
      default:
        return '服务端未启动'
    }
  }
  if (st.role === 'client') {
    switch (st.state) {
      case 'connected':
        return `已连接到服务端 ${st.peerName}`
      case 'connecting':
        return '正在连接服务端…'
      case 'error':
        return '连接服务端失败'
      default:
        return '客户端未连接'
    }
  }
  return '未启动'
})

const statusDetail = computed(() => {
  const st = status.value
  if (st.message) return st.message
  if (st.role === 'server' && st.state === 'connected') {
    const hint = st.remoteActive
      ? `鼠标当前在被控端 · 按 ${info.value?.hotkey || 'Ctrl+Alt+F12'} 立即切回`
      : '把鼠标移到本机屏幕边缘即可切换到被控端'
    return `${hint} · 被控端 ${st.peerAddr}`
  }
  if (st.role === 'server' && st.state === 'listening') {
    return `监听 ${st.localAddr || st.listenAddr}`
  }
  if (st.role === 'client' && st.state === 'connected') {
    return `服务端 ${st.peerAddr}`
  }
  if (st.role === 'client' && st.state === 'connecting') {
    return `正在连接 ${st.serverAddr}`
  }
  return '选择一种模式启动：主控端接键鼠，被控端被远程控制'
})

const connectTargets = computed(() => {
  const ips = info.value?.ips ?? []
  if (ips.length === 0) return [`<本机IP>:${port.value}`]
  return ips.map((ip) => `${ip}:${port.value}`)
})

function addLog(level: string, message: string, time?: string) {
  logs.value.unshift({
    id: ++uid,
    level,
    message,
    time: time || new Date().toTimeString().slice(0, 8),
  })
  if (logs.value.length > 200) logs.value.length = 200
}

function errText(e: unknown): string {
  if (e instanceof Error) return e.message
  return String(e)
}

const helperInstalling = ref(false)

async function installHelper() {
  if (helperInstalling.value) return
  helperInstalling.value = true
  try {
    await FlowService.InstallHelper()
    addLog('info', '已请求以管理员身份安装权限助手，请在 UAC 弹窗中点击「是」')
    // 等服务安装并连上后刷新状态
    setTimeout(async () => {
      try {
        info.value = await FlowService.GetLocalInfo()
      } catch {
        /* ignore */
      }
      helperInstalling.value = false
    }, 4500)
  } catch (e) {
    addLog('error', errText(e))
    helperInstalling.value = false
  }
}

async function startServer() {
  busy.value = true
  try {
    status.value = await FlowService.StartServer(Number(port.value) || 0, name.value, side.value)
  } catch (e) {
    addLog('error', errText(e))
  } finally {
    busy.value = false
  }
}

async function stopServer() {
  busy.value = true
  try {
    status.value = await FlowService.StopServer()
  } catch (e) {
    addLog('error', errText(e))
  } finally {
    busy.value = false
  }
}

async function connect() {
  if (!addr.value.trim()) {
    addLog('error', '请先填写服务端地址')
    return
  }
  busy.value = true
  try {
    status.value = await FlowService.Connect(addr.value.trim(), name.value)
  } catch (e) {
    addLog('error', errText(e))
  } finally {
    busy.value = false
  }
}

async function disconnect() {
  busy.value = true
  try {
    status.value = await FlowService.Disconnect()
  } catch (e) {
    addLog('error', errText(e))
  } finally {
    busy.value = false
  }
}

function onTransfer(ev: TransferEvent) {
  if (ev.state === 'cancelled') {
    transfers.value = transfers.value.filter((t) => t.direction !== ev.direction)
    return
  }
  const existing = transfers.value.find((t) => t.direction === ev.direction)
  if (ev.state === 'start' || !existing) {
    transfers.value = [{ ...ev, key: ev.direction }, ...transfers.value.filter((t) => t.direction !== ev.direction)]
  } else {
    Object.assign(existing, ev)
    transfers.value = [existing, ...transfers.value.filter((t) => t.direction !== ev.direction)]
  }
  if (transfers.value.length > 6) transfers.value.length = 6
}

function pendingHint(t: TransferItem): string {
  if (t.direction === 'send') {
    return '对端按 Ctrl+V 时才会开始传输文件内容。'
  }
  return '在资源管理器按 Ctrl+V 会直接把文件下载到当前文件夹；在其他程序中粘贴会先下载到临时目录并放入剪贴板。'
}

function pct(t: TransferItem): number {
  if (t.state === 'done') return 100
  if (!t.bytesTotal || t.bytesTotal <= 0) return 0
  return Math.min(100, Math.round((t.bytesDone / t.bytesTotal) * 100))
}

function fmtBytes(n: number): string {
  if (!n) return '0 B'
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB']
  let i = 0
  let v = n
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024
    i++
  }
  return `${i === 0 ? v.toFixed(0) : v.toFixed(1)} ${units[i]}`
}

function transferLabel(t: TransferItem): string {
  if (t.state === 'pending') {
    return t.direction === 'send' ? '已发送文件清单 · 等待对端粘贴' : '待粘贴 · 尚未传输'
  }
  const dir = t.direction === 'send' ? '发送到对端' : '接收自对端'
  switch (t.state) {
    case 'done':
      return `${dir}完成 · ${t.count} 个文件`
    case 'error':
      return `${dir}失败`
    default:
      return `${dir}中 · 文件 ${t.index}/${t.count || '?'}`
  }
}

onMounted(async () => {
  offs.push(
    Events.On('flow:status', (ev) => {
      status.value = ev.data as Status
    }),
  )
  offs.push(
    Events.On('flow:log', (ev) => {
      const d = ev.data as LogEvent
      addLog(d.level, d.message, d.time)
    }),
  )
  offs.push(
    Events.On('flow:clipboard', (ev) => {
      const d = ev.data as ClipEvent
      clipEvents.value.unshift({ ...d, id: ++uid })
      if (clipEvents.value.length > 50) clipEvents.value.length = 50
    }),
  )
  offs.push(
    Events.On('flow:transfer', (ev) => {
      onTransfer(ev.data as TransferEvent)
    }),
  )
  offs.push(
    Events.On('flow:config', (ev) => {
      void applyConfig(ev.data as AppConfig)
    }),
  )

  try {
    const [li, st, cfg, hist] = await Promise.all([
      FlowService.GetLocalInfo(),
      FlowService.GetStatus(),
      FlowService.GetConfig(),
      FlowService.GetLogs(),
    ])
    info.value = li
    status.value = st
    // Startup logs (e.g. auto-connect on launch) may have been emitted before
    // this window finished loading; merge the history without duplicates.
    const seen = new Set(logs.value.map((l) => `${l.time}|${l.level}|${l.message}`))
    for (const l of hist ?? []) {
      const key = `${l.time}|${l.level}|${l.message}`
      if (!seen.has(key)) addLog(l.level, l.message, l.time)
    }
    await applyConfig(cfg)
    configLoaded.value = true
  } catch (e) {
    addLog('error', errText(e))
  }
})

onBeforeUnmount(() => {
  if (saveTimer) clearTimeout(saveTimer)
  offs.forEach((off) => off())
  offs = []
})
</script>

<template>
  <div class="app">
    <header class="topbar">
      <div class="brand">
        <img class="brand-mark" src="/favicon.svg" alt="" />
        <div class="brand-text">
          <h1>WindowMouseFlow</h1>
          <p>键鼠跨屏共享 · 剪贴板同步 · 文件复制互传</p>
        </div>
      </div>
      <div class="status-pill" :class="statusTone">
        <span class="dot"></span>
        <span>{{ statusTitle }}</span>
      </div>
    </header>

    <section class="status-bar" :class="statusTone">
      <span class="status-bar-title">{{ statusTitle }}</span>
      <span class="status-bar-detail">{{ statusDetail }}</span>
      <span v-if="status.role === 'server' && status.state === 'connected'" class="remote-flag" :class="{ on: status.remoteActive }">
        {{ status.remoteActive ? '鼠标在被控端' : '鼠标在本机' }}
      </span>
    </section>

    <main class="layout">
      <!-- ============ 左列：模式与配置 ============ -->
      <div class="col col-left">
        <!-- 服务端 -->
        <section class="card" :class="{ live: serverActive }">
          <div class="card-head">
            <div class="card-title">
              <span class="card-icon">🖥️</span>
              <div>
                <h2>主控端 · 服务端</h2>
                <p class="card-sub">本机连接物理键盘鼠标，并监听等待被控端接入</p>
              </div>
            </div>
            <span v-if="serverActive" class="chip chip-ok">运行中</span>
          </div>

          <p class="card-desc">
            鼠标移动到本机屏幕<strong>{{ side === 'right' ? '右' : '左' }}</strong>边缘时会进入被控端屏幕；
            在被控端屏幕的另一侧边缘移出即可返回本机。切屏时会把原屏幕当前剪贴板复制到新屏幕：文本、图片直接写入，文件只同步清单，对端按 <kbd>Ctrl+V</kbd> 时才传输内容；两边内容相同会跳过重复同步。
          </p>

          <div class="form-grid">
            <label class="field">
              <span>监听端口</span>
              <input v-model.number="port" type="number" min="1" max="65535" :disabled="serverActive || busy" />
            </label>
            <label class="field">
              <span>被控端屏幕位置</span>
              <select v-model="side" :disabled="serverActive || busy">
                <option value="right">在本机右侧</option>
                <option value="left">在本机左侧</option>
              </select>
            </label>
          </div>

          <div v-if="serverActive" class="addr-box">
            <span class="addr-label">被控端连接地址</span>
            <code v-for="t in connectTargets" :key="t" class="addr-code">{{ t }}</code>
          </div>

          <div class="actions">
            <button v-if="!serverActive" class="btn btn-primary" :disabled="busy" @click="startServer">
              启动服务端
            </button>
            <button v-else class="btn btn-danger" :disabled="busy" @click="stopServer">
              停止服务端
            </button>
            <span class="hint">紧急切回：<kbd>{{ info?.hotkey || 'Ctrl+Alt+F12' }}</kbd></span>
          </div>
        </section>

        <!-- 客户端 -->
        <section class="card" :class="{ live: clientActive }">
          <div class="card-head">
            <div class="card-title">
              <span class="card-icon">💻</span>
              <div>
                <h2>被控端 · 客户端</h2>
                <p class="card-sub">接受主控端的键鼠控制，切屏时同步剪贴板与文件</p>
              </div>
            </div>
            <span v-if="clientActive" class="chip chip-ok">已连接</span>
          </div>

          <p class="card-desc">
            连接后主控端的鼠标进入本屏幕，键盘输入会注入本机；在本机复制的文本、图片或文件会在切回主控端时同步给主控端。
            主控端复制的文件在本机按 <kbd>Ctrl+V</kbd> 时才会下载：在资源管理器里直接写入当前文件夹，在其他程序中先下载到临时目录并放入剪贴板。
          </p>

          <div class="form-grid single">
            <label class="field">
              <span>服务端地址</span>
              <input v-model.trim="addr" type="text" placeholder="192.168.1.10:24800" :disabled="clientActive || busy" />
            </label>
          </div>

          <div class="actions">
            <button v-if="!clientActive" class="btn btn-primary" :disabled="busy" @click="connect">
              连接服务端
            </button>
            <button v-else class="btn btn-danger" :disabled="busy" @click="disconnect">
              断开连接
            </button>
            <span v-if="status.role === 'client' && status.state === 'error' && status.message" class="hint hint-err">
              {{ status.message }}
            </span>
          </div>
        </section>

        <!-- 启动设置 -->
        <section class="card card-quiet">
          <h2 class="small-title">启动设置</h2>
          <label class="toggle-row">
            <input v-model="autoStart" type="checkbox" />
            <span class="toggle-text">
              <strong>开机自启动</strong>
              <em>登录 Windows 后自动运行本程序（写入当前用户启动项）</em>
            </span>
          </label>
          <label class="toggle-row">
            <input v-model="autoConnect" type="checkbox" />
            <span class="toggle-text">
              <strong>启动后自动连接</strong>
              <em>按上次模式自动监听 / 连接服务端，失败持续重试、断线自动重连；上次模式：{{ lastModeLabel }}</em>
            </span>
          </label>
          <div class="save-line" :class="saveState">
            <span v-if="saveState === 'saving'">正在保存配置…</span>
            <span v-else-if="saveState === 'saved'">✓ 配置已保存到本地数据库</span>
            <span v-else-if="saveState === 'error'">保存失败：{{ saveError }}</span>
            <span v-else>配置自动保存到本地数据库</span>
          </div>
        </section>

        <!-- 本机信息 -->
        <section class="card card-quiet">
          <h2 class="small-title">本机信息</h2>
          <dl class="info-list">
            <div>
              <dt>主机名</dt>
              <dd>{{ info?.name || '-' }}</dd>
            </div>
            <div>
              <dt>程序版本</dt>
              <dd>v{{ info?.version || '-' }}</dd>
            </div>
            <div>
              <dt>局域网 IP</dt>
              <dd>
                <code v-for="ip in info?.ips ?? []" :key="ip" class="ip-chip">{{ ip }}</code>
                <span v-if="!info?.ips?.length">-</span>
              </dd>
            </div>
            <div>
              <dt>屏幕分辨率</dt>
              <dd>{{ info ? `${info.screenW} × ${info.screenH}` : '-' }}</dd>
            </div>
            <div>
              <dt>接收目录</dt>
              <dd class="mono">{{ info?.recvDir || '-' }}</dd>
            </div>
            <div>
              <dt>配置数据库</dt>
              <dd class="mono">{{ info?.dbPath || '-' }}</dd>
            </div>
            <div>
              <dt>权限助手</dt>
              <dd class="helper-cell">
                <span class="helper-state" :class="{ ok: info?.helperConnected }">
                  {{ info?.helperConnected ? '已连接 · 可控制 UAC 弹窗与管理员窗口' : '未连接 · 仅能控制普通窗口' }}
                </span>
                <button
                  v-if="!info?.helperConnected"
                  class="mini-btn"
                  type="button"
                  :disabled="helperInstalling"
                  @click="installHelper"
                >
                  {{ helperInstalling ? '安装中…' : '安装/修复' }}
                </button>
              </dd>
            </div>
          </dl>
        </section>
      </div>

      <!-- ============ 右列：活动 ============ -->
      <div class="col col-right">
        <!-- 文件传输 -->
        <section class="card">
          <div class="card-head compact">
            <div class="card-title">
              <span class="card-icon">📁</span>
              <h2>文件传输</h2>
            </div>
            <span class="chip">{{ transfers.length ? `${transfers.length} 项` : '空闲' }}</span>
          </div>

          <div v-if="transfers.length === 0" class="empty">
            在资源管理器中复制文件或文件夹（Ctrl+C），对端按 Ctrl+V 时才会开始传输：在资源管理器里粘贴会直接写入当前文件夹。
          </div>
          <ul v-else class="transfer-list">
            <li v-for="t in transfers" :key="t.key" class="transfer-item" :class="t.state">
              <div class="transfer-top">
                <span class="transfer-dir">{{ t.direction === 'send' ? '↑ 发送' : '↓ 接收' }}</span>
                <span class="transfer-state">{{ transferLabel(t) }}</span>
                <span v-if="t.state !== 'pending'" class="transfer-pct">{{ pct(t) }}%</span>
              </div>
              <div v-if="t.state !== 'pending'" class="progress"><div class="progress-fill" :style="{ width: pct(t) + '%' }"></div></div>
              <div class="transfer-meta">
                <span class="transfer-name" :title="t.current">{{ t.current || '-' }}</span>
                <span>{{ fmtBytes(t.bytesDone) }} / {{ fmtBytes(t.bytesTotal) }}</span>
              </div>
              <div v-if="t.state === 'pending'" class="transfer-hint">{{ pendingHint(t) }}</div>
              <div v-if="t.state !== 'pending' && t.message" class="transfer-err">{{ t.message }}</div>
            </li>
          </ul>
        </section>

        <!-- 剪贴板 -->
        <section class="card grow">
          <div class="card-head compact">
            <div class="card-title">
              <span class="card-icon">📋</span>
              <h2>剪贴板同步</h2>
            </div>
            <span class="chip">{{ clipEvents.length ? `${clipEvents.length} 条` : '空闲' }}</span>
          </div>

          <div v-if="clipEvents.length === 0" class="empty">
            复制内容先留在本机剪贴板；切换屏幕时把原屏幕当前剪贴板复制到新屏幕（文本与图片直接写入，文件只传清单、粘贴时再拉取内容），相同内容自动跳过。
          </div>
          <ul v-else class="clip-list">
            <li v-for="c in clipEvents" :key="c.id" class="clip-item">
              <span class="clip-dir" :class="c.direction">{{ c.direction === 'send' ? '→ 发送' : '← 接收' }}</span>
              <span class="clip-kind">{{ c.kind === 'files' ? `文件 ×${c.size}` : c.kind === 'image' ? '图片' : `文本 ${c.size} 字` }}</span>
              <span class="clip-preview" :title="c.preview">{{ c.preview }}</span>
              <span class="clip-time" :title="c.copiedAt ? `同步于 ${c.time}` : ''">{{ c.copiedAt ? `复制于 ${c.copiedAt}` : c.time }}</span>
            </li>
          </ul>
        </section>

        <!-- 日志 -->
        <section class="card log-card">
          <div class="card-head compact">
            <div class="card-title">
              <span class="card-icon">📜</span>
              <h2>运行日志</h2>
            </div>
            <span class="chip">{{ logs.length }} 条</span>
          </div>
          <div v-if="logs.length === 0" class="empty">暂无日志</div>
          <ul v-else class="log-list">
            <li v-for="l in logs" :key="l.id" class="log-item" :class="l.level">
              <span class="log-time">{{ l.time }}</span>
              <span class="log-level">{{ l.level.toUpperCase() }}</span>
              <span class="log-msg">{{ l.message }}</span>
            </li>
          </ul>
        </section>
      </div>
    </main>
  </div>
</template>
