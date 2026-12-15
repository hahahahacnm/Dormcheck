<template>
  <section class="rounded-2xl border border-blue-100 bg-white p-5 shadow-sm sm:p-6">
    <div class="flex flex-wrap items-center justify-between gap-3">
      <div>
        <h2 class="text-base font-bold text-slate-900">人工恢复</h2>
        <p class="mt-1 text-xs leading-5 text-slate-500">修复配置后，将今日刷新失败的未锁定、未封禁账号均匀安排在一小时内补刷。今日已成功的账号跳过，补刷后重新检查活动。</p>
      </div>
      <button type="button" :disabled="starting || status?.running || !loaded" class="inline-flex items-center gap-2 rounded-lg bg-blue-700 px-4 py-2 text-sm font-semibold text-white hover:bg-blue-800 disabled:opacity-50" @click="start">
        <RefreshCw :size="16" :class="{ 'animate-spin': starting || status?.running }" />
        {{ starting || status?.running ? '恢复中…' : '补刷今日失败 Cookie' }}
      </button>
    </div>
    <div v-if="status?.stage" class="mt-3 rounded-lg bg-slate-50 px-3 py-2 text-xs leading-6 text-slate-600" role="status">
      <p>{{ status.message }}</p>
      <p>共 {{ status.total }} 个 · 成功 {{ status.success }} · 失败 {{ status.failed }} · 跳过 {{ status.skipped }}</p>
      <p v-if="status.running && status.refresh_deadline_at">补刷计划截至 {{ new Date(status.refresh_deadline_at).toLocaleTimeString() }}；上游响应缓慢时可能延后。</p>
      <progress v-if="status.running && status.stage === 'refreshing'" class="mt-1 h-1.5 w-full accent-blue-600" :value="status.success + status.failed + status.skipped" :max="status.total || 1" />
    </div>
    <p v-if="error" class="mt-2 text-xs text-rose-700" role="alert">{{ error }} <button type="button" class="underline" @click="poll">重新读取进度</button></p>
  </section>
</template>

<script setup lang="ts">
import { onMounted, onUnmounted, ref } from 'vue'
import { RefreshCw } from 'lucide-vue-next'
import { getRecoveryStatus, startRecovery, type RecoveryStatus } from '../api/admin'
const emit = defineEmits<{ completed: [] }>()
const status = ref<RecoveryStatus | null>(null)
const starting = ref(false)
const loaded = ref(false)
const error = ref('')
let timer: ReturnType<typeof setTimeout> | undefined
let disposed = false

function schedule() {
  clearTimeout(timer)
  if (!disposed) timer = setTimeout(poll, status.value?.running ? 2500 : 15000)
}
async function poll() {
  try {
    const wasRunning = status.value?.running
    status.value = await getRecoveryStatus()
    loaded.value = true
    error.value = ''
    if (wasRunning && !status.value.running) emit('completed')
  } catch {
    error.value = '无法读取恢复进度，请检查网络连接。'
  } finally {
    schedule()
  }
}
async function start() {
  starting.value = true
  error.value = ''
  try {
    status.value = await startRecovery()
  } catch (e: any) {
    error.value = e?.response?.data?.error || '启动失败，请检查网络后重新读取进度。'
    if (e?.response?.data?.status) status.value = e.response.data.status
  } finally {
    starting.value = false
    schedule()
  }
}
onMounted(poll)
onUnmounted(() => { disposed = true; clearTimeout(timer) })
</script>
