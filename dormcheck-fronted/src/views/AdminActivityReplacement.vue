<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from 'vue'
import { useRoute, RouterLink } from 'vue-router'
import { ArrowLeft, ArrowRight, Plus, Trash2 } from 'lucide-vue-next'
import {
  cancelActivityReplacement, checkActivityReplacement, confirmActivityReplacement,
  getActivityReplacement, getAdminActivityTasks, getReplacementActivityOptions,
  type ActivityMapping, type ActivityReplacementJob, type ActivityTaskSummary, type ReplacementActivityOption,
} from '../api/admin'

const route = useRoute()
const activities = ref<ActivityTaskSummary[]>([])
const mappings = ref<ActivityMapping[]>([{ from: String(route.query.from || ''), to: '' }])
const job = ref<ActivityReplacementJob | null>(null)
const error = ref('')
const busy = ref(false)
const accepted = ref(false)
const candidateLists = ref<Record<string, ReplacementActivityOption[]>>({})
const candidateLoading = ref('')
const live = computed(() => Boolean(job.value && ['checking', 'ready', 'applying'].includes(job.value.stage)))
let timer: ReturnType<typeof setTimeout> | undefined
let disposed = false
const storageKey = 'dormcheck_activity_replacement_job'
const total = computed(() => (job.value?.groups || []).reduce((sum, item) => sum + item.count, 0))
const messageOf = (cause: unknown) => (cause as { response?: { data?: { error?: string } } })?.response?.data?.error || (cause instanceof Error ? cause.message : '操作失败')

function schedulePoll() {
  if (disposed) return
  clearTimeout(timer)
  if (live.value) timer = setTimeout(poll, 2000)
}
async function poll() {
  if (!job.value || disposed) return
  try {
    job.value = await getActivityReplacement(job.value.id)
    error.value = ''
    if (!live.value) sessionStorage.removeItem(storageKey)
  } catch (cause) {
    error.value = messageOf(cause)
    // A missing snapshot (for example after restart) requires a new check.
    if ((cause as { response?: { status?: number } })?.response?.status === 404) {
      job.value = null
      sessionStorage.removeItem(storageKey)
    }
  } finally { schedulePoll() }
}
async function check() {
  error.value = ''
  busy.value = true
  accepted.value = false
  try {
    job.value = await checkActivityReplacement(mappings.value.map(item => ({ from: item.from.trim(), to: item.to.trim() })))
    sessionStorage.setItem(storageKey, job.value.id)
    schedulePoll()
  } catch (cause) { error.value = messageOf(cause) }
  finally { busy.value = false }
}
async function loadCandidates(sourceID: string) {
  if (!sourceID || candidateLoading.value) return
  candidateLoading.value = sourceID
  error.value = ''
  try {
    const result = await getReplacementActivityOptions(sourceID)
    candidateLists.value[sourceID] = result.activities || []
    if (!result.activities?.length) error.value = '该原活动的查询样本暂无可挂载的新活动。'
  } catch (cause) { error.value = messageOf(cause) }
  finally { candidateLoading.value = '' }
}
async function confirm() {
  if (!job.value || !accepted.value) return
  busy.value = true
  error.value = ''
  try {
    job.value = await confirmActivityReplacement(job.value.id)
    schedulePoll()
  } catch (cause) { error.value = messageOf(cause); await poll() }
  finally { busy.value = false }
}
async function cancel() {
  if (!job.value) return
  busy.value = true
  try {
    job.value = await cancelActivityReplacement(job.value.id)
    sessionStorage.removeItem(storageKey)
    accepted.value = false
    clearTimeout(timer)
  } catch (cause) { error.value = messageOf(cause) }
  finally { busy.value = false }
}
onMounted(async () => {
  const saved = sessionStorage.getItem(storageKey)
  if (saved) {
    try { job.value = await getActivityReplacement(saved); schedulePoll() }
    catch { sessionStorage.removeItem(storageKey) }
  }
  try { activities.value = await getAdminActivityTasks() }
  catch (cause) { error.value = messageOf(cause) }
})
onUnmounted(() => { disposed = true; clearTimeout(timer) })
</script>

<template>
  <section class="mx-auto max-w-6xl space-y-5">
    <header class="space-y-3">
      <RouterLink to="/admin/tasks" class="inline-flex items-center gap-1 text-sm text-blue-700"><ArrowLeft :size="16" />返回任务管理</RouterLink>
      <h1 class="text-2xl font-bold">活动批量替换</h1>
    </header>
    <p v-if="error" role="alert" class="rounded-xl border border-rose-200 bg-rose-50 p-4 text-sm text-rose-700">{{ error }}</p>
    <section class="rounded-2xl border border-blue-100 bg-white p-4 shadow-sm sm:p-6">
      <form class="space-y-4" @submit.prevent="check">
        <div class="flex items-center justify-between gap-2">
          <h2 class="font-semibold">替换关系</h2>
          <button type="button" :disabled="live || busy || mappings.length >= 20" class="inline-flex items-center gap-1 text-sm text-blue-700 disabled:opacity-40" @click="mappings.push({ from: '', to: '' })"><Plus :size="16" />添加一组</button>
        </div>
        <div v-for="(item, index) in mappings" :key="index" class="grid items-end gap-3 rounded-xl bg-slate-50 p-3 sm:grid-cols-[1fr_auto_1fr_auto]">
          <label class="min-w-0 text-xs text-slate-500">原活动
            <select v-model="item.from" required :disabled="live || busy" class="mt-1 block w-full min-w-0 rounded-lg border border-slate-200 bg-white px-3 py-2.5 text-sm text-slate-800">
              <option disabled value="">选择原活动及其任务队列</option>
              <option v-for="activity in activities" :key="activity.activity_id" :value="activity.activity_id">{{ activity.activity_name }} · ID {{ activity.activity_id }} · {{ activity.task_count }} 个任务</option>
            </select>
          </label>
          <ArrowRight class="mb-3 hidden text-slate-400 sm:block" :size="18" />
          <div class="min-w-0 text-xs text-slate-500">
            <div class="flex items-center justify-between gap-2"><label :for="`target-${index}`">目标活动 ID</label><button type="button" :disabled="live || busy || !item.from || Boolean(candidateLoading)" class="text-blue-700 disabled:opacity-40" @click="loadCandidates(item.from)">{{ candidateLoading === item.from ? '查询中…' : '查询可选活动' }}</button></div>
            <input :id="`target-${index}`" v-model.trim="item.to" required inputmode="numeric" pattern="[1-9][0-9]*" :disabled="live || busy" placeholder="输入新的活动 ID，或查询后选择" class="mt-1 block w-full rounded-lg border border-slate-200 bg-white px-3 py-2.5 text-sm text-slate-800" />
            <select v-if="candidateLists[item.from]?.length" :value="item.to" :disabled="live || busy" aria-label="从样本可见活动中选择目标" class="mt-2 block w-full min-w-0 rounded-lg border border-blue-200 bg-white px-2 py-2 text-xs text-slate-700" @change="item.to = ($event.target as HTMLSelectElement).value"><option value="">从候选中选择（提交前仍需抽样校验）</option><option v-for="option in candidateLists[item.from]" :key="option.id" :value="option.id">{{ option.name }} · ID {{ option.id }} · {{ option.time_range }}</option></select>
          </div>
          <button type="button" :disabled="live || busy || mappings.length === 1" class="mb-0.5 justify-self-end rounded-lg p-2.5 text-slate-400 hover:bg-rose-50 hover:text-rose-600 disabled:opacity-30" aria-label="删除该替换关系" @click="mappings.splice(index, 1)"><Trash2 :size="18" /></button>
        </div>
        <p class="text-xs leading-6 text-slate-500">每个原活动组最多抽样 3 个正常账号，优先复用现有会话；抽样不代表所有学生均可见。封禁、锁定和重复任务会全量检查。只替换校验时已挂载原 ID 的任务，保留地点和通知邮箱；原本手动暂停的任务仍保持暂停。</p>
        <div class="flex flex-wrap gap-3">
          <button :disabled="busy || live" class="rounded-lg bg-blue-600 px-4 py-2.5 text-sm font-semibold text-white disabled:opacity-40">{{ busy ? '处理中…' : '校验并预览' }}</button>
          <button v-if="live && job?.stage !== 'applying'" type="button" :disabled="busy" class="rounded-lg border border-slate-200 px-4 py-2.5 text-sm text-slate-600 disabled:opacity-40" @click="cancel">取消本次校验</button>
        </div>
      </form>
    </section>
    <section v-if="job" class="overflow-hidden rounded-2xl border border-blue-100 bg-white shadow-sm" aria-live="polite">
      <div class="border-b border-slate-100 p-4 sm:p-5">
        <h2 class="font-semibold">{{ job.stage === 'done' ? '替换完成' : job.stage === 'ready' ? '替换预览' : '校验结果' }}</h2>
        <p class="mt-2 text-sm" :class="job.stage === 'failed' ? 'text-rose-700' : 'text-slate-600'">{{ job.message }}</p>
        <p v-if="job.stage === 'ready'" class="mt-2 text-xs text-slate-400">校验有效至 {{ new Date(job.expires_at).toLocaleTimeString() }}；期间任务有变化将整批拒绝提交。</p>
      </div>
      <div class="divide-y divide-slate-100">
        <article v-for="group in job.groups || []" :key="group.from" class="space-y-3 p-4 sm:p-5">
          <div class="grid gap-3 sm:grid-cols-[1fr_auto_1fr_auto] sm:items-center">
            <div><p class="text-xs text-slate-400">原活动 · ID {{ group.from }}</p><p class="mt-1 text-sm font-semibold">{{ group.old_name || '—' }}</p></div>
            <ArrowRight :size="18" class="hidden text-blue-400 sm:block" />
            <div><p class="text-xs text-slate-400">目标活动 · ID {{ group.to }}</p><p class="mt-1 text-sm font-semibold">{{ group.new_name || '尚未确认' }}</p><p v-if="group.time_range" class="mt-1 text-xs text-slate-500">{{ group.time_range }} · {{ group.start_date }} 至 {{ group.end_date }}</p></div>
            <span class="text-sm text-blue-700">{{ group.count }} 个任务</span>
          </div>
          <p v-if="group.error" class="text-sm text-rose-700">{{ group.error }}</p>
          <details v-if="group.samples?.length" class="rounded-lg bg-slate-50 p-3 text-xs text-slate-500">
            <summary class="cursor-pointer">查看 {{ group.samples.length }} 个抽样账号及结果</summary>
            <ul class="mt-2 space-y-2"><li v-for="sample in group.samples" :key="sample.stu_id" :class="sample.error ? 'text-rose-600' : 'text-slate-600'">{{ sample.stu_id }}：{{ sample.error || '目标活动可见且有效' }}</li></ul>
          </details>
        </article>
      </div>
      <div v-if="job.stage === 'ready'" class="space-y-4 border-t border-blue-100 bg-blue-50/40 p-4 sm:p-5">
        <label class="flex items-start gap-2 text-sm leading-6 text-slate-700"><input v-model="accepted" type="checkbox" class="mt-1.5" />我已核对以上一对一关系及适用范围，确认替换 {{ total }} 个任务，并理解抽样校验的覆盖范围。</label>
        <button :disabled="!accepted || busy" class="rounded-lg bg-blue-600 px-5 py-2.5 text-sm font-semibold text-white disabled:opacity-40" @click="confirm">确认整批替换</button>
      </div>
    </section>
  </section>
</template>
