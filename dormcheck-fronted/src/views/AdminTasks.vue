<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { RouterLink } from 'vue-router'
import { ArrowRightLeft, RefreshCw, X } from 'lucide-vue-next'
import PaginationControls from '../components/PaginationControls.vue'
import { getAdminActivityTasks, getAdminTaskList, updateAdminTask, toggleAdminTask, type ActivityTaskSummary, type AdminTask } from '../api/admin'

const activities = ref<ActivityTaskSummary[]>([])
const tasks = ref<AdminTask[]>([])
const query = ref('')
const activityID = ref('')
const status = ref('')
const page = ref(1)
const total = ref(0)
const pageSize = 25
const loading = ref(false)
const saving = ref(false)
const error = ref('')
const notice = ref('')
const selected = ref<AdminTask | null>(null)
const form = ref({ activity_id: '', address: '', longitude: 0, latitude: 0, notify_email: '' })
let loadVersion = 0
const messageOf = (cause: unknown) => (cause as { response?: { data?: { error?: string } } })?.response?.data?.error || (cause instanceof Error ? cause.message : '操作失败')

async function load(nextPage = page.value) {
  const version = ++loadVersion
  loading.value = true
  error.value = ''
  try {
    const result = await getAdminTaskList({ q: query.value, activity_id: activityID.value, status: status.value, page: nextPage, page_size: pageSize })
    if (version !== loadVersion) return
    tasks.value = result.tasks
    total.value = result.total
    page.value = nextPage
  } catch (cause) { if (version === loadVersion) error.value = messageOf(cause) }
  finally { if (version === loadVersion) loading.value = false }
}
function edit(task: AdminTask) {
  selected.value = task
  notice.value = ''
  form.value = { activity_id: task.ActivityID, address: task.Address, longitude: task.Longitude, latitude: task.Latitude, notify_email: task.NotifyEmail }
  window.scrollTo({ top: 0, behavior: 'smooth' })
}
async function save() {
  if (!selected.value) return
  saving.value = true
  error.value = ''
  try {
    await updateAdminTask(selected.value.ID, form.value)
    selected.value = null
    notice.value = '任务已保存'
    await load()
    activities.value = await getAdminActivityTasks()
  } catch (cause) { error.value = messageOf(cause) }
  finally { saving.value = false }
}
async function toggle(task: AdminTask) {
  saving.value = true
  error.value = ''
  try { await toggleAdminTask(task.ID, !task.Enabled); await load() }
  catch (cause) { error.value = messageOf(cause) }
  finally { saving.value = false }
}
function resultLabel(task: AdminTask) {
  if (task.ExecutionBlockedReason) return '受限'
  if (!task.Enabled) return '已暂停'
  return ({ pending: '待执行', success: '成功', failed: '失败' } as Record<string, string>)[task.ExecStatus] || task.ExecStatus
}
onMounted(async () => {
  await load()
  try { activities.value = await getAdminActivityTasks() }
  catch (cause) { error.value = messageOf(cause) }
})
</script>

<template>
  <section class="mx-auto max-w-7xl space-y-5">
    <header class="flex flex-wrap items-center justify-between gap-3">
      <h1 class="text-2xl font-bold">任务管理 <span class="ml-2 text-sm font-normal text-slate-400">{{ total }} 个任务</span></h1>
      <RouterLink to="/admin/tasks/replace" class="inline-flex items-center gap-2 rounded-lg bg-blue-600 px-4 py-2.5 text-sm font-semibold text-white"><ArrowRightLeft :size="17" />活动批量替换</RouterLink>
    </header>
    <p v-if="error" role="alert" class="rounded-xl border border-rose-200 bg-rose-50 p-4 text-sm text-rose-700">{{ error }}</p>
    <p v-if="notice" role="status" class="rounded-xl bg-blue-50 p-3 text-sm text-blue-700">{{ notice }}</p>
    <section v-if="selected" class="rounded-2xl border border-blue-200 bg-white p-4 shadow-sm sm:p-6">
      <div class="mb-4 flex items-start justify-between gap-2"><div><h2 class="font-semibold">{{ selected.Name }} · {{ selected.StuID }}</h2><p class="mt-1 text-xs text-slate-500">任务 #{{ selected.ID }} · {{ selected.ActivityName }}（{{ selected.ActivityID }}）</p></div><button :disabled="saving" aria-label="关闭详情" class="p-1 text-slate-400 disabled:opacity-40" @click="selected = null"><X :size="20" /></button></div>
      <p v-if="selected.ActivityIssue || selected.ExecutionBlockedReason" class="mb-4 rounded-lg bg-amber-50 p-3 text-sm text-amber-800">{{ selected.ExecutionBlockedReason || selected.ActivityIssue }}</p>
      <form class="grid gap-4 sm:grid-cols-2" @submit.prevent="save">
        <label class="text-xs text-slate-500">活动 ID<input v-model.trim="form.activity_id" required inputmode="numeric" pattern="[1-9][0-9]*" class="mt-1 block w-full rounded-lg border border-slate-200 px-3 py-2 text-sm text-slate-900" /></label>
        <label class="text-xs text-slate-500">通知邮箱<input v-model.trim="form.notify_email" type="email" class="mt-1 block w-full rounded-lg border border-slate-200 px-3 py-2 text-sm text-slate-900" /></label>
        <label class="text-xs text-slate-500 sm:col-span-2">地点名称<input v-model.trim="form.address" required class="mt-1 block w-full rounded-lg border border-slate-200 px-3 py-2 text-sm text-slate-900" /></label>
        <label class="text-xs text-slate-500">经度<input v-model.number="form.longitude" required type="number" step="any" min="-180" max="180" class="mt-1 block w-full rounded-lg border border-slate-200 px-3 py-2 text-sm text-slate-900" /></label>
        <label class="text-xs text-slate-500">纬度<input v-model.number="form.latitude" required type="number" step="any" min="-90" max="90" class="mt-1 block w-full rounded-lg border border-slate-200 px-3 py-2 text-sm text-slate-900" /></label>
        <p class="text-xs text-slate-500 sm:col-span-2">活动 ID 变更时会验证该学生的可见活动及有效期，并同步执行时段。</p>
        <div class="sm:col-span-2"><button :disabled="saving" class="rounded-lg bg-blue-600 px-5 py-2 text-sm font-semibold text-white disabled:opacity-40">{{ saving ? '保存中…' : '保存修改' }}</button></div>
      </form>
    </section>
    <section class="overflow-hidden rounded-2xl border border-blue-100 bg-white shadow-sm">
      <form class="flex flex-wrap gap-2 border-b border-slate-100 p-4" @submit.prevent="load(1)">
        <input v-model.trim="query" placeholder="搜索学生、学号、活动或绑定用户" aria-label="搜索任务" class="min-w-48 flex-1 rounded-lg border border-slate-200 px-3 py-2 text-sm" />
        <select v-model="activityID" aria-label="筛选活动" class="min-w-0 max-w-full rounded-lg border border-slate-200 bg-white px-3 py-2 text-sm sm:max-w-64"><option value="">全部活动</option><option v-for="activity in activities" :key="activity.activity_id" :value="activity.activity_id">{{ activity.activity_name }} · {{ activity.activity_id }}</option></select>
        <select v-model="status" aria-label="筛选状态" class="rounded-lg border border-slate-200 bg-white px-3 py-2 text-sm"><option value="">全部状态</option><option value="running">运行中</option><option value="paused">已暂停</option><option value="success">成功</option><option value="failed">失败</option></select>
        <button :disabled="loading" class="rounded-lg bg-blue-600 px-4 py-2 text-sm text-white disabled:opacity-40">查询</button>
        <button type="button" :disabled="loading" aria-label="刷新列表" class="rounded-lg border border-slate-200 p-2 text-slate-500 disabled:opacity-40" @click="load()"><RefreshCw :size="17" /></button>
      </form>
      <div class="overflow-x-auto">
        <table class="w-full min-w-[740px] text-left text-sm">
          <thead class="bg-slate-50 text-xs text-slate-500"><tr><th class="px-4 py-3 font-medium">学生</th><th class="px-4 py-3 font-medium">活动</th><th class="px-4 py-3 font-medium">执行结果</th><th class="px-4 py-3 font-medium">操作</th></tr></thead>
          <tbody class="divide-y divide-slate-100">
            <tr v-for="task in tasks" :key="task.ID">
              <td class="px-4 py-3"><p class="font-medium" :title="(task.bound_users || []).map(user => user.username).join('、')">{{ task.Name || '未命名' }}</p><p class="mt-1 text-[11px] text-slate-400">{{ task.StuID }}</p></td>
              <td class="max-w-72 px-4 py-3"><p class="truncate" :title="task.ActivityName">{{ task.ActivityName }}</p><p class="mt-1 text-[11px] text-slate-400">ID {{ task.ActivityID }} · {{ task.ActivityTimeRange }}</p></td>
              <td class="max-w-80 px-4 py-3"><p :class="!task.Enabled || task.ExecStatus === 'failed' ? 'text-amber-700' : 'text-slate-700'">{{ resultLabel(task) }} <span class="ml-2 text-xs text-slate-400">{{ task.RetryCount }}/{{ task.MaxRetry }} 次</span></p><p v-if="task.ActivityIssue || task.ExecutionBlockedReason || task.LastError" class="mt-1 max-w-72 truncate text-xs text-rose-600" :title="task.ExecutionBlockedReason || task.ActivityIssue || task.LastError">{{ task.ExecutionBlockedReason || task.ActivityIssue || task.LastError }}</p><p v-if="task.ExecutedAt && !task.ExecutedAt.startsWith('0001-')" class="mt-1 text-[11px] text-slate-400">{{ new Date(task.ExecutedAt).toLocaleString() }}</p></td>
              <td class="whitespace-nowrap px-4 py-3"><button class="text-xs font-medium text-blue-700" @click="edit(task)">详情 / 修改</button><button :disabled="saving || (!task.Enabled && task.ActivityState === 'upstream_disabled')" class="ml-3 text-xs text-slate-500 disabled:opacity-30" @click="toggle(task)">{{ task.Enabled ? '暂停' : '启用' }}</button></td>
            </tr>
          </tbody>
        </table>
      </div>
      <p v-if="!tasks.length" class="p-10 text-center text-sm text-slate-400">{{ loading ? '正在读取任务…' : '暂无匹配任务' }}</p>
      <footer class="flex flex-wrap items-center justify-between gap-3 border-t border-slate-100 p-4"><span class="text-xs text-slate-400">共 {{ total }} 个任务</span><PaginationControls :page="page" :total-pages="Math.max(1, Math.ceil(total / pageSize))" :loading="loading" @change="load" /></footer>
    </section>
  </section>
</template>
