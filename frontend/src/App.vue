<script setup lang="ts">
import MainPanel from './components/MainPanel.vue'
import TransferPopup from './components/TransferPopup.vue'

// 同一个前端包同时服务两个窗口：
//   /                      主控制面板
//   /?view=transfer-popup  文件传输进度弹窗
const view = new URLSearchParams(window.location.search).get('view')
const isTransferPopup = view === 'transfer-popup'
</script>

<template>
  <TransferPopup v-if="isTransferPopup" />
  <MainPanel v-else />
</template>
