<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref } from 'vue'
import { Events } from '@wailsio/runtime'
import { FlowService } from '../../bindings/changeme'
import type { TransferEvent } from '../../bindings/changeme/internal/kvm'

// 文件传输进度弹窗：显示当前复制 / 传输的文件信息、进度条、速度。
// 窗口由 Go 后端在收到 flow:transfer 事件时显示，空闲一段时间后自动隐藏。

const byDirection = reactive<Record<string, TransferEvent>>({})
const lastDirection = ref<'send' | 'recv'>('recv')
const speeds = reactive<Record<string, number>>({})
const samples: Record<string, { bytes: number; at: number }> = {}

let off: (() => void) | null = null
let pollTimer: ReturnType<typeof setInterval> | undefined

function isBusyState(s: string): boolean {
  return s === 'start' || s === 'progress' || s === 'pending'
}

function storeEvent(ev: TransferEvent, touchLast: boolean) {
  const dir = ev.direction === 'send' ? 'send' : 'recv'
  if (ev.state === 'cancelled') {
    delete byDirection[dir]
    delete speeds[dir]
    delete samples[dir]
    return
  }
  if (touchLast) lastDirection.value = dir

  if (ev.state === 'progress' || ev.state === 'start') {
    const now = performance.now()
    const prev = samples[dir]
    if (prev && now > prev.at && ev.bytesDone >= prev.bytes) {
      const inst = ((ev.bytesDone - prev.bytes) * 1000) / (now - prev.at)
      const old = speeds[dir] || 0
      speeds[dir] = old > 0 ? old * 0.65 + inst * 0.35 : inst
    }
    samples[dir] = { bytes: ev.bytesDone, at: now }
  } else {
    delete speeds[dir]
    delete samples[dir]
  }
  byDirection[dir] = { ...ev }
}

function sameEvent(a: TransferEvent | undefined, b: TransferEvent): boolean {
  if (!a) return false
  return (
    a.state === b.state &&
    a.current === b.current &&
    a.index === b.index &&
    a.count === b.count &&
    a.bytesDone === b.bytesDone &&
    a.bytesTotal === b.bytesTotal &&
    a.message === b.message
  )
}

function pickBusyDirection() {
  const recvBusy = byDirection['recv'] && isBusyState(byDirection['recv'].state)
  const sendBusy = byDirection['send'] && isBusyState(byDirection['send'].state)
  if (sendBusy && !recvBusy) lastDirection.value = 'send'
  else if (recvBusy && !sendBusy) lastDirection.value = 'recv'
}

async function resync(touchLast: boolean) {
  try {
    const list = await FlowService.GetTransfers()
    for (const ev of list ?? []) {
      const dir = ev.direction === 'send' ? 'send' : 'recv'
      if (!sameEvent(byDirection[dir], ev)) storeEvent(ev, touchLast)
    }
  } catch {
    /* ignore transient errors while the backend is shutting down */
  }
}

const active = computed<TransferEvent | null>(() => {
  const recv = byDirection['recv']
  const send = byDirection['send']
  const order = lastDirection.value === 'send' ? [send, recv] : [recv, send]
  for (const ev of order) {
    if (ev && isBusyState(ev.state)) return ev
  }
  for (const ev of order) {
    if (ev) return ev
  }
  return null
})

const direction = computed(() => (active.value?.direction === 'send' ? 'send' : 'recv'))
const state = computed(() => active.value?.state || '')
const tone = computed(() => {
  switch (state.value) {
    case 'done':
      return 'done'
    case 'error':
      return 'error'
    case 'pending':
      return 'pending'
    default:
      return 'active'
  }
})

const percent = computed(() => {
  const t = active.value
  if (!t) return 0
  if (t.state === 'done') return 100
  if (!t.bytesTotal || t.bytesTotal <= 0) return 0
  return Math.min(100, Math.max(0, Math.round((t.bytesDone / t.bytesTotal) * 100)))
})

const title = computed(() => {
  const t = active.value
  if (!t) return '文件传输'
  const send = t.direction === 'send'
  switch (t.state) {
    case 'pending':
      return send ? '已复制文件 · 等待对端粘贴' : '对端复制了文件 · 待粘贴'
    case 'start':
    case 'progress':
      return send ? '正在发送文件到对端' : '正在接收来自对端的文件'
    case 'done':
      return send ? '文件发送完成' : '文件接收完成'
    case 'error':
      return send ? '文件发送失败' : '文件接收失败'
    default:
      return '文件传输'
  }
})

const detail = computed(() => {
  const t = active.value
  if (!t) return ''
  const count = t.count || 0
  if (t.state === 'pending') {
    const total = fmtBytes(t.bytesTotal)
    if (t.direction === 'send') {
      return `${count} 个文件 · ${total} · 对端按 Ctrl+V 时开始传输`
    }
    return `${count} 个文件 · ${total} · 在资源管理器按 Ctrl+V 粘贴到当前文件夹`
  }
  if (t.state === 'start' || t.state === 'progress') {
    return `${t.current || '-'} · 文件 ${t.index}/${count}`
  }
  if (t.state === 'done') {
    return `${count} 个文件 · ${fmtBytes(t.bytesDone || t.bytesTotal)}`
  }
  return t.message || `${count} 个文件`
})

const bytesText = computed(() => {
  const t = active.value
  if (!t) return ''
  if (t.state === 'pending') return `共 ${fmtBytes(t.bytesTotal)}`
  return `${fmtBytes(t.bytesDone)} / ${fmtBytes(t.bytesTotal)}`
})

const speedText = computed(() => {
  const t = active.value
  if (!t || (t.state !== 'start' && t.state !== 'progress')) return ''
  const sp = speeds[direction.value]
  return sp && sp > 0 ? `${fmtBytes(Math.round(sp))}/s` : ''
})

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

function closePopup() {
  void FlowService.HideTransferPopup()
}

onMounted(async () => {
  off = Events.On('flow:transfer', (ev) => {
    storeEvent(ev.data as TransferEvent, true)
  })
  await resync(true)
  pickBusyDirection()
  // 兜底轮询：只在有进行中的传输时刷新，防止窗口隐藏期间漏掉事件。
  pollTimer = setInterval(() => {
    const busy = Object.values(byDirection).some((t) => isBusyState(t.state))
    if (busy) void resync(false)
  }, 600)
})

onBeforeUnmount(() => {
  if (off) off()
  if (pollTimer) clearInterval(pollTimer)
})
</script>

<template>
  <div class="popup" :class="[tone, direction]">
    <div class="popup-head">
      <span class="popup-badge">{{ direction === 'send' ? '↑' : '↓' }}</span>
      <span class="popup-title">{{ title }}</span>
      <button class="popup-close" title="关闭" @click="closePopup">×</button>
    </div>
    <div class="popup-detail" :title="detail">{{ detail || '等待文件传输…' }}</div>
    <div class="popup-progress">
      <div class="popup-progress-fill" :style="{ width: percent + '%' }"></div>
    </div>
    <div class="popup-foot">
      <span class="popup-bytes">{{ bytesText }}</span>
      <span v-if="speedText" class="popup-speed">{{ speedText }}</span>
      <span class="popup-pct">{{ percent }}%</span>
    </div>
  </div>
</template>
