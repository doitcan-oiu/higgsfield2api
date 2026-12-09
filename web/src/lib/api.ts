export type JobStatus = 'queued' | 'in_progress' | 'completed' | 'failed'
export type JobKind = 'image' | 'video'
export interface Job {
  kind: JobKind
  id: string
  owner_id: string
  account_id: string
  model: string
  seconds: string
  size: string
  status: JobStatus
  progress: number
  created_at: number
  completed_at: number
  credits_used: number | null
  error: string
}
export interface LogEntry {
  id: number
  time: number
  level: 'info' | 'warn' | 'error'
  event: string
  message: string
  account_id?: string
  job_id?: string
  job_status?: JobStatus
  credits_used: number | null
}
export type AccountStatus = 'ready' | 'login_required' | 'workspace_required' | 'unavailable'
export interface AccountPlan {
  plan?: string
  subscription_trial?: boolean
  subscription_trial_source?: 'upstream' | 'manual'
  subscription_trial_expires_at?: number
  mcp_trial?: boolean
  trial_expires_at?: number
}
export interface Account extends AccountPlan {
  status: AccountStatus
  name?: string
  email?: string
  deletable: boolean
  onboarding?: boolean
  cooldown_until?: number
  maintenance_until?: number
  id: string
  enabled: boolean
  active: number
}
export interface Workspace {
  id: string
  name: string
}
export interface AccountDetail extends AccountPlan {
  status: AccountStatus
  mcp_unlim_available?: boolean
  mcp_unlim_models?: string[] | null
  mcp_unlim_model_names?: Record<string, string>
  mcp_unlim_audio_models?: { id: string; name?: string }[]
  name?: string
  email?: string
  credits?: number
  workspace_id?: string
  workspaces: Workspace[]
}
export interface LoginFlow {
  status:
    | 'idle'
    | 'starting'
    | 'awaiting_authorization'
    | 'processing'
    | 'canceling'
    | 'succeeded'
    | 'failed'
    | 'expired'
    | 'canceled'
  authorize_url?: string
  expires_at?: number
  message?: string
}
export interface Settings {
  revision: number
  max_active_total: number
  max_active_per_account: number
  poll_seconds: number
  poll_parallelism: number
  poll_per_account: number
}
export type ProxyMode = 'global' | 'private' | 'direct'
export type ProxyProtocol = 'http' | 'https' | 'socks5' | 'socks5h'
export interface ProxyConnection {
  protocol: ProxyProtocol
  host: string
  port: string
}
export interface ProxyConfig {
  mode: ProxyMode
  configured: boolean
  address: string
  connection?: ProxyConnection
  has_credentials: boolean
  revision: number
}
export interface ProxyChoice {
  mode: ProxyMode
  connection?: ProxyConnection & { username: string; password: string }
}
export interface KindStats {
  total: number
  queued: number
  running: number
  completed: number
  failed: number
  timed_count: number
  elapsed_seconds: number
}
export interface Sample {
  image: number
  video: number
  time: number
  total: number
  completed: number
  failed: number
}
export interface Overview {
  metrics: { total: number; active: number; completed: number; failed: number }
  by_kind: Record<JobKind, KindStats>
  media_storage: Record<JobKind, { files: number; bytes: number; pending: number; retrying: number }>
  series: Sample[]
  accounts: Account[]
  recent: Job[]
  settings: Settings
}
export interface Page<T> {
  items: T[]
  page: number
  total: number
  limit: number
}
export interface AccountLoads extends Page<Account> {
  total_accounts: number
  ready_accounts: number
  total_active: number
  per_account: number
  global_limit: number
}
export class ApiError extends Error {
  constructor(
    readonly status: number,
    message: string,
  ) {
    super(message)
  }
}
const root = '/admin/api'
export async function request<T>(
  path: string,
  method = 'GET',
  data?: unknown,
  signal?: AbortSignal,
): Promise<T> {
  const response = await fetch(root + path, {
    method,
    credentials: 'same-origin',
    cache: 'no-store',
    signal,
    headers: {
      Accept: 'application/json',
      ...(data !== undefined ? { 'Content-Type': 'application/json' } : {}),
    },
    body: data !== undefined ? JSON.stringify(data) : undefined,
  })
  if (!response.ok) {
    if (response.status === 401 && path !== '/session')
      window.dispatchEvent(new Event('admin-session-expired'))
    const fallback =
      response.status === 401
        ? '管理凭据无效或会话已过期'
        : '请求失败（HTTP ' + response.status + '）'
    const body = await response.json().catch(() => null)
    throw new ApiError(response.status, body?.error?.message || fallback)
  }
  if (response.status === 204) return undefined as T
  const content = await response.text()
  return content ? (JSON.parse(content) as T) : (undefined as T)
}
export const accountPath = (id: string) => '/accounts/' + encodeURIComponent(id)
export const jobPreviewURL = (id: string) => root + '/jobs/' + encodeURIComponent(id) + '/preview'
export function errorMessage(error: unknown) {
  return error instanceof Error ? error.message : '请求失败，请重试'
}
export function query(params: Record<string, string | number | undefined>) {
  const values = new URLSearchParams()
  for (const [k, v] of Object.entries(params))
    if (v !== undefined && v !== '') values.set(k, String(v))
  return values.toString()
}
