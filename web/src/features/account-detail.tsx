import { Choice } from '@/components/choice'
import { useEffect, useRef, useState } from 'react'
import { Copy, KeyRound, Layers3, LoaderCircle, Network } from 'lucide-react'
import { Badge, ErrorBox, Loading, Success } from '@/components/common'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { useResource } from '@/hooks/use-resource'
import { accountPath, errorMessage, request, type AccountDetail, type LoginFlow } from '@/lib/api'
import { accountLabels, accountName, accountPlanLabel, dateTime, modelName, number, trialExpiryLabel } from '@/lib/display'
import { officialAuthorization } from './authorization-link'
import { AuthorizationCallback } from './authorization-callback'
import { ProxySettings } from './proxy-settings'

function ModelList({ models }: { models: { id: string; name?: string }[] }) {
  return (
    <ul className="divide-y">
      {models.map(({ id, name }) => (
        <li key={id} className="py-1">
          {name && name !== id && <span className="block">{name}</span>}
          <code className="select-all break-all text-xs text-muted-foreground">{id}</code>
        </li>
      ))}
    </ul>
  )
}

function AuthorizationLink({ href }: { href: string }) {
  const input = useRef<HTMLInputElement>(null)
  const [feedback, setFeedback] = useState('')

  async function copy() {
    try {
      await navigator.clipboard.writeText(href)
      setFeedback('已复制授权链接。')
    } catch {
      input.current?.focus()
      input.current?.select()
      setFeedback('已选中链接，请手动复制。')
    }
  }

  return (
    <div className="space-y-2">
      <Label htmlFor="official-authorization-link">官方授权链接</Label>
      <div className="flex gap-2">
        <Input
          id="official-authorization-link"
          ref={input}
          value={href}
          readOnly
          aria-describedby="authorization-copy-help"
          className="font-mono"
          onFocus={(event) => event.currentTarget.select()}
        />
        <Button type="button" onClick={copy}>
          <Copy />
          复制链接
        </Button>
      </div>
      <p id="authorization-copy-help" role="status" className="text-sm text-muted-foreground">
        {feedback || '复制链接，粘贴到本机浏览器的新标签页完成登录。'}
      </p>
    </div>
  )
}

export interface SelectedAccount {
  id: string
  watch: boolean
  initial?: LoginFlow
  serial: number
}
export function AccountDetailPanel({
  selected,
  busy,
  error,
  start,
  cancel,
  onFlow,
  onGone,
  refreshAccounts,
}: {
  selected: SelectedAccount
  busy: boolean
  error: string
  start: (id: string) => void
  cancel: () => void
  onFlow: (id: string, flow: LoginFlow) => void
  onGone: (id: string) => void
  refreshAccounts: () => void
}) {
  const path = accountPath(selected.id)
  const [watch, setWatch] = useState(selected.watch)
  const flow = useResource<LoginFlow>(path + '/login', watch ? 2200 : 0)
  const detail = useResource<AccountDetail>(path)
  const [workspace, setWorkspace] = useState('')
  const [saving, setSaving] = useState(false)
  const [workspaceError, setWorkspaceError] = useState('')
  const [savingTrial, setSavingTrial] = useState(false)
  const [trialError, setTrialError] = useState('')
  const [notice, setNotice] = useState('')
  const [submittingCallback, setSubmittingCallback] = useState(false)
  const last = useRef('')
  const state = flow.data ?? selected.initial
  const d = detail.data
  useEffect(() => {
    setWorkspace(d?.workspace_id || '')
  }, [d?.workspace_id])
  useEffect(() => {
    if (flow.errorStatus === 404 || detail.errorStatus === 404) onGone(selected.id)
  }, [flow.errorStatus, detail.errorStatus, selected.id, onGone])
  useEffect(() => {
    if (!state) return
    onFlow(selected.id, state)
    if (['starting', 'awaiting_authorization', 'processing', 'canceling'].includes(state.status)) {
      setWatch(true)
    } else if (state.status === 'idle') {
      setWatch(false)
    } else {
      setWatch(false)
      if (
        last.current !== state.status &&
        (selected.watch ||
          last.current === 'awaiting_authorization' ||
          last.current === 'processing')
      ) {
        if (state.status === 'succeeded') setNotice('账号授权成功，已保存此账号的 MCP 授权。')
        detail.refresh()
        refreshAccounts()
      }
    }
    last.current = state.status
  }, [state, selected.id, selected.watch, onFlow, refreshAccounts, detail.refresh])
  async function saveWorkspace() {
    if (saving || busy || !workspace) return
    setSaving(true)
    setWorkspaceError('')
    setNotice('')
    try {
      await request(path + '/workspace', 'PUT', { workspace_id: workspace })
      setNotice('计费工作区已更新。')
      detail.refresh()
      refreshAccounts()
    } catch (err) {
      setWorkspaceError(errorMessage(err))
    } finally {
      setSaving(false)
    }
  }
  async function setTrialLabel(active: boolean) {
    if (savingTrial || !d?.workspace_id || !d.plan) return
    setSavingTrial(true)
    setTrialError('')
    setNotice('')
    try {
      await request(path + '/subscription-trial', 'PUT', {
        workspace_id: d.workspace_id, plan: d.plan, active,
      })
      setNotice(active ? '已将当前工作区的套餐标记为订阅试用。' : '已取消订阅试用标记。')
      refreshAccounts()
    } catch (err) {
      setTrialError(errorMessage(err))
    } finally {
      detail.refresh()
      setSavingTrial(false)
    }
  }
  const waiting = state?.status === 'awaiting_authorization'
  const processing = state?.status === 'processing'
  const canceling = state?.status === 'canceling'
  const linkExpired = waiting && !!state.expires_at && state.expires_at * 1000 <= Date.now()
  const href = waiting && !linkExpired ? officialAuthorization(state?.authorize_url) : null
  const booting = state?.status === 'starting' || (selected.watch && !state)
  return (
    <div className="space-y-4">
      {error && <ErrorBox message={error} />}
      {detail.error && detail.errorStatus !== 404 && (
        <ErrorBox message={detail.error} retry={detail.refresh} />
      )}
      {d ? (
        <>
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="min-w-0">
              <p className="break-all font-semibold">{accountName({ ...d, id: selected.id })}</p>
              {d.email && d.email !== accountName(d) && (
                <p className="break-all text-xs text-muted-foreground">{d.email}</p>
              )}
              <p className="text-xs text-muted-foreground">{accountPlanLabel(d) || 'Higgsfield 账号'}</p>
            </div>
            <Badge value={d.status}>{accountLabels[d.status]}</Badge>
          </div>
          <dl className="grid grid-cols-2 gap-3 rounded-md border p-3 text-sm [&_dt]:text-xs [&_dt]:text-muted-foreground [&_dd]:mt-1 [&_dd]:break-words">
            <div>
              <dt>积分余额</dt>
              <dd>{typeof d.credits === 'number' ? number(d.credits) : '—'}</dd>
            </div>
            <div>
              <dt>计费工作区</dt>
              <dd>
                {d.workspaces?.find((w) => w.id === d.workspace_id)?.name ||
                  d.workspace_id ||
                  '尚未选择'}
              </dd>
            </div>
            {d.subscription_trial_source === 'upstream' && (
              <div className="col-span-2">
                <dt>订阅试用</dt>
                <dd>{d.subscription_trial_expires_at || d.subscription_trial
                  ? trialExpiryLabel(d.subscription_trial_expires_at) : '当前无订阅试用'}</dd>
              </div>
            )}
            {(d.mcp_trial || Boolean(d.trial_expires_at)) && (
              <div className="col-span-2">
                <dt>MCP 试用到期时间</dt>
                <dd>{trialExpiryLabel(d.trial_expires_at)}</dd>
              </div>
            )}
            {typeof d.mcp_unlim_available === 'boolean' && (
              <div className="col-span-2">
                <dt>MCP 免费生成额度</dt>
                <dd>{d.mcp_unlim_available ? '可用' : '当前不可用'}</dd>
              </div>
            )}
            {(d.mcp_unlim_available ?? (d.mcp_trial || d.subscription_trial)) && (
              <div className="col-span-2">
                <dt>
                  网关 Unlimited 模型（图片、视频）
                  {d.mcp_unlim_models && ` · ${number(d.mcp_unlim_models.length)} 个`}
                </dt>
                <dd>{d.mcp_unlim_models?.length ? (
                  <ModelList models={d.mcp_unlim_models.map(id => ({ id, name: d.mcp_unlim_model_names?.[id] || modelName(id) }))} />
                ) : (d.mcp_unlim_models ? '暂无匹配模型' : 'Higgsfield 未返回逐项模型清单')}</dd>
              </div>
            )}
            {d.mcp_unlim_audio_models && d.mcp_unlim_audio_models.length > 0 && (
              <div className="col-span-2">
                <dt>上游支持 Unlimited 的音频模型 · {number(d.mcp_unlim_audio_models.length)} 个</dt>
                <dd><ModelList models={d.mcp_unlim_audio_models} /></dd>
                <dd className="text-xs text-muted-foreground">网关尚未提供音频生成接口。</dd>
              </div>
            )}
          </dl>
          {d.status === 'ready' && d.workspace_id && d.plan && d.subscription_trial_source !== 'upstream' && (
            <section className="space-y-2">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div className="space-y-1">
                  <h3 className="text-sm font-medium">订阅试用标记</h3>
                  <p className="text-xs text-muted-foreground">
                    {d.subscription_trial_source === 'manual' ? '管理员已标记。' : 'Higgsfield 未提供订阅试用状态。'}
                    标记生效后，公共账号池只会为匹配的任务尝试使用此工作区的 Unlimited 权益。实际可用性由 Higgsfield 确认。
                  </p>
                  {d.subscription_trial_source === 'manual' && d.subscription_trial_expires_at ? (
                    <p className="text-xs text-muted-foreground">标记到期时间 · {dateTime(d.subscription_trial_expires_at)}</p>
                  ) : null}
                </div>
                <Button
                  type="button" variant="outline" size="sm"
                  disabled={savingTrial || saving || detail.loading || busy}
                  onClick={() => setTrialLabel(d.subscription_trial_source !== 'manual')}
                >
                  {savingTrial ? '保存中…' : d.subscription_trial_source === 'manual' ? '取消订阅试用标记' : '标记为订阅试用'}
                </Button>
              </div>
              {trialError && <ErrorBox message={trialError} />}
            </section>
          )}
        </>
      ) : (
        detail.loading && <Loading />
      )}
      {notice && <Success>{notice}</Success>}
      <section className="space-y-3 border-t pt-4">
        <h3 className="flex items-center gap-2 text-sm font-semibold">
          <KeyRound className="size-4" />
          Higgsfield 授权
        </h3>
        {flow.error && flow.errorStatus !== 404 && (
          <ErrorBox message={flow.error} retry={flow.refresh} />
        )}
        {(state?.status === 'failed' || state?.status === 'expired') && (
          <ErrorBox message={state.message || '授权未完成，请重新开始。'} />
        )}
        {(booting || processing || canceling) && (
          <p role="status" className="flex items-center gap-2 text-sm text-muted-foreground">
            <LoaderCircle className="size-4 shrink-0 animate-spin" />
            {canceling
              ? '正在取消授权…'
              : processing
                ? '正在确认授权结果…'
                : '正在准备此账号的 MCP 授权链接…'}
          </p>
        )}
        {waiting && !href && (
          <ErrorBox
            message={
              linkExpired
                ? '授权链接已过期，请重新发起授权。'
                : '官方授权链接不可用，请取消并重试。'
            }
          />
        )}
        {href && <AuthorizationLink key={href} href={href} />}
        {href && (
          <AuthorizationCallback
            key={'callback:' + href}
            accountID={selected.id}
            disabled={busy}
            onBusyChange={setSubmittingCallback}
            onRefresh={flow.refresh}
          />
        )}
        <div className="flex flex-wrap gap-2">
          {waiting || processing || booting || canceling ? (
            <Button variant="outline" onClick={cancel} disabled={busy || submittingCallback || processing || canceling}>
              取消授权
            </Button>
          ) : (
            <Button
              variant="outline"
              onClick={() => start(selected.id)}
              disabled={busy || saving || !state}
            >
              <KeyRound />
              重新授权
            </Button>
          )}
        </div>
      </section>
      {!waiting && !booting && !processing && !canceling && d?.workspaces?.length ? (
        <section className="space-y-3 border-t pt-4">
          <h3 className="flex items-center gap-2 text-sm font-semibold">
            <Layers3 className="size-4" />
            选择工作区
          </h3>
          <p className="text-xs text-muted-foreground">账号就绪后会自动接收任务。</p>
          <div className="flex flex-wrap items-center gap-2">
            <Choice
              label="计费工作区"
              placeholder="选择计费工作区"
              value={workspace}
              onChange={setWorkspace}
              options={d.workspaces.map((w) => ({ value: w.id, label: w.name || w.id }))}
            />
            <Button
              size="sm"
              disabled={!workspace || workspace === d.workspace_id || saving || busy}
              onClick={saveWorkspace}
            >
              {saving ? '保存中…' : '保存'}
            </Button>
          </div>
          {workspaceError && <ErrorBox message={workspaceError} />}
        </section>
      ) : null}
      <section className="space-y-3 border-t pt-4">
        <h3 className="flex items-center gap-2 text-sm font-semibold">
          <Network className="size-4" />
          账号代理
        </h3>
        <ProxySettings path={path + '/proxy'} />
      </section>
    </div>
  )
}
