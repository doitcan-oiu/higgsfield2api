import type { AccountPlan, Job, JobStatus, LogEntry } from './api'

export const jobLabels: Record<string, string> = {
  queued: '排队中',
  in_progress: '生成中',
  completed: '已完成',
  failed: '已失败',
}
export const levelLabels: Record<string, string> = { info: '信息', warn: '警告', error: '错误' }
export function dateTime(epoch: number, short = false) {
  if (!epoch) return '—'
  return new Intl.DateTimeFormat('zh-CN', {
    ...(short ? {} : { year: 'numeric' as const }),
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    hour12: false,
  }).format(epoch * 1000)
}
export const number = (v: number) => new Intl.NumberFormat('zh-CN').format(v)

export function duration(totalSeconds: number, samples = 1) {
  if (!samples || !Number.isFinite(totalSeconds) || totalSeconds < 0) return '—'
  const seconds = Math.round(totalSeconds / samples)
  if (seconds < 60) return seconds + ' 秒'
  const minutes = Math.floor(seconds / 60)
  if (minutes < 60) return minutes + ' 分 ' + (seconds % 60) + ' 秒'
  return Math.floor(minutes / 60) + ' 小时 ' + (minutes % 60) + ' 分'
}

export function jobDuration(job: Job, now = Math.floor(Date.now() / 1000)) {
  if (!job.created_at || job.created_at < 0) return '—'
  const end = job.status === 'queued' || job.status === 'in_progress' ? now : job.completed_at
  return duration(end - job.created_at)
}

export function accountName(account: { name?: string; email?: string; id?: string }) {
  return account.name?.trim() || account.email?.trim() || account.id || 'Higgsfield 账号'
}

export function trialExpiryLabel(expiresAt?: number) {
  if (!expiresAt) return '上游未提供到期时间'
  return (expiresAt <= Date.now() / 1000 ? '已到期 · ' : '') + dateTime(expiresAt)
}

const creditNumber = new Intl.NumberFormat('zh-CN', { maximumSignificantDigits: 21 })

function actualCredits(used: number | null, status?: JobStatus) {
  if (used != null) return creditNumber.format(used) + ' 积分'
  if (status === 'queued' || status === 'in_progress') return '待结算'
  if (status === 'completed' || status === 'failed') return '上游未提供'
  return '未核实'
}

export function jobCredits(job: Job) {
  return actualCredits(job.credits_used, job.status)
}

export function logCredits(log: LogEntry) {
  if (!log.job_id && log.credits_used == null) return '—'
  return actualCredits(log.credits_used, log.job_status)
}
export const modelNames: Record<string, string> = {
  'gpt-image-2': 'GPT Image 2',
  gpt_image_2: 'GPT Image 2',
  nano_banana_pro: 'Nano Banana Pro',
  nano_banana_2: 'Nano Banana 2',
  seedance1_5: 'Seedance 1.5',
  seedance_2_0: 'Seedance 2.0',
  seedance_2_5: 'Seedance 2.5',
  kling3_0_turbo: 'Kling 3.0 Turbo',
}
export const modelName = (name: string) => modelNames[name] || name

const planNames: Record<string, string> = {
  free: 'Free', starter: 'Starter', plus: 'Plus', ultra: 'Ultra',
  team: 'Team', scale: 'Scale', enterprise: 'Enterprise',
}

export function accountPlanLabel(a: AccountPlan, now = Date.now() / 1000): string {
  const raw = a.plan?.trim() || ''
  const mcpPlan = /^(mcp[ _-](free[ _-])?trial|unlimited[ _-]mcp[ _-]trial)$/i.test(raw)
  const plan = mcpPlan ? '' : (planNames[raw.toLowerCase()] || raw)
  const subscription = a.subscription_trial && (!a.subscription_trial_expires_at || a.subscription_trial_expires_at > now)
  const mcp = a.mcp_trial && (!a.trial_expires_at || a.trial_expires_at > now)
  if (subscription) return plan ? plan + ' 试用' : '订阅试用'
  if (mcp) return plan ? plan + ' · MCP 试用' : 'MCP 试用'
  return plan || (mcpPlan && a.trial_expires_at && a.trial_expires_at <= now ? 'MCP 试用已到期' : '')
}

export const accountLabels = {
  ready: '已就绪',
  login_required: '待授权',
  workspace_required: '待选工作区',
  unavailable: '暂不可用',
}
