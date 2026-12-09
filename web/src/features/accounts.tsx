import {
  AlertDialog,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from '@/components/ui/alert-dialog'
import { useCallback, useEffect, useRef, useState } from 'react'
import { KeyRound, LoaderCircle, Network, Plus, RefreshCw, Trash2, UsersRound } from 'lucide-react'
import { AccountSchedule } from '@/components/account-schedule'
import { Empty, ErrorBox, Loading, PageIntro, Success } from '@/components/common'
import { Button } from '@/components/ui/button'
import { Card, CardAction, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { useResource } from '@/hooks/use-resource'
import {
  accountPath,
  ApiError,
  errorMessage,
  request,
  type Account,
  type LoginFlow,
  type ProxyChoice,
} from '@/lib/api'
import { accountName, accountPlanLabel, number, trialExpiryLabel } from '@/lib/display'
import { AccountDetailPanel, type SelectedAccount } from './account-detail'
import { pendingAccount, rememberAccount } from './authorization-link'
import { ProxyForm } from './proxy-settings'

export function Accounts() {
  const accounts = useResource<{ items: Account[] }>('/accounts', 20000)
  const refreshAccounts = accounts.refresh
  const [selected, setSelected] = useState<SelectedAccount | null>(null)
  const [customizingProxy, setCustomizingProxy] = useState(false)
  const [removing, setRemoving] = useState<Account | null>(null)
  const [busy, setBusy] = useState('')
  const [error, setError] = useState('')
  const [notice, setNotice] = useState('')
  const operation = useRef('')
  const sequence = useRef(0)
  const mounted = useRef(true)
  const restoreChecked = useRef(false)
  const dismissedDuringStart = useRef(false)
  function lock(name: string) {
    if (operation.current) return false
    operation.current = name
    setBusy(name)
    return true
  }
  function unlock() {
    operation.current = ''
    if (mounted.current) setBusy('')
  }
  useEffect(() => {
    mounted.current = true
    return () => {
      mounted.current = false
    }
  }, [])
  function openAccount(id: string, watch = false, initial?: LoginFlow) {
    setCustomizingProxy(false)
    setError('')
    setNotice('')
    setSelected({ id, watch, initial, serial: ++sequence.current })
  }
  useEffect(() => {
    if (!accounts.data || restoreChecked.current) return
    restoreChecked.current = true
    if (operation.current || selected || customizingProxy) return
    const items = accounts.data.items || []
    const stored = pendingAccount()
    const target =
      items.find((a) => a.id === stored) ??
      items.find((a) => a.onboarding) ??
      items.find((a) => a.status === 'workspace_required')
    if (target) openAccount(target.id, !!target.onboarding || target.id === stored)
    else if (stored) rememberAccount(null)
  }, [accounts.data, selected, customizingProxy])
  const onFlow = useCallback((id: string, flow: LoginFlow) => {
    if (['starting', 'awaiting_authorization', 'processing', 'canceling'].includes(flow.status)) {
      rememberAccount(id)
    } else if (['idle', 'succeeded', 'canceled', 'failed', 'expired'].includes(flow.status)) {
      if (pendingAccount() === id) rememberAccount(null)
    }
  }, [])
  const onGone = useCallback(
    (id: string) => {
      if (pendingAccount() === id) rememberAccount(null)
      setSelected((current) => (current?.id === id ? null : current))
      refreshAccounts()
    },
    [refreshAccounts],
  )
  async function start(id?: string, proxy?: ProxyChoice) {
    if (!lock('start')) return
    restoreChecked.current = true
    dismissedDuringStart.current = false
    setError('')
    setNotice('')
    let accountID = id
    try {
      let login: LoginFlow
      if (id) login = await request<LoginFlow>(accountPath(id) + '/login', 'POST', {})
      else {
        const result = await request<{ id: string; login: LoginFlow }>(
          '/accounts/onboard',
          'POST',
          proxy ? { proxy } : {},
        )
        accountID = result.id
        login = result.login
      }
      if (!accountID) throw new Error('网关未返回授权账号。')
      onFlow(accountID, login)
      if (!mounted.current) return
      if (!dismissedDuringStart.current) openAccount(accountID, true, login)
      refreshAccounts()
    } catch (err) {
      if (proxy && !dismissedDuringStart.current) throw err
      if (mounted.current) setError(errorMessage(err))
    } finally {
      unlock()
    }
  }
  async function cancel() {
    if (!selected || !lock('cancel')) return
    const id = selected.id
    setError('')
    try {
      try {
        await request(accountPath(id) + '/login', 'DELETE')
      } catch (err) {
        if (!(err instanceof ApiError && err.status === 404)) throw err
      }
      onGone(id)
      setNotice('已取消本次授权。')
    } catch (err) {
      setError(errorMessage(err))
    } finally {
      unlock()
    }
  }
  function closePanel() {
    if (operation.current === 'start') {
      dismissedDuringStart.current = true
      setBusy('closing')
    } else if (operation.current) return
    setCustomizingProxy(false)
    setSelected(null)
    setError('')
  }
  async function remove() {
    if (!removing || !lock('delete')) return
    setError('')
    try {
      try {
        await request(accountPath(removing.id), 'DELETE')
      } catch (err) {
        if (!(err instanceof ApiError && err.status === 404)) throw err
      }
      onGone(removing.id)
      setRemoving(null)
      setNotice('账号已删除。')
    } catch (err) {
      setError(errorMessage(err))
    } finally {
      unlock()
    }
  }
  const rows = accounts.data?.items || []
  const pendingID = pendingAccount()
  const selectedRow = rows.find((a) => a.id === selected?.id)
  const starting = busy === 'start'
  return (
    <>
      <PageIntro title="账号管理" description="连接 Higgsfield 账号，查看授权状态和计费工作区。">
        <Button onClick={() => start()} disabled={!!busy}>
          <Plus />
          添加账号
        </Button>
        <Button
          variant="outline"
          disabled={!!busy}
          onClick={() => {
            setError('')
            setCustomizingProxy(true)
          }}
        >
          <Network />
          指定代理添加
        </Button>
        <Button variant="outline" onClick={refreshAccounts}>
          <RefreshCw />
          刷新
        </Button>
      </PageIntro>
      {error && !selected && !removing && <ErrorBox message={error} />}
      {notice && <Success>{notice}</Success>}
      {accounts.error && <ErrorBox message={accounts.error} retry={refreshAccounts} />}
      <Card className="min-w-0">
        <CardHeader>
          <CardTitle>
            <h2 className="flex items-center gap-2">
              <UsersRound className="size-4" />
              账号列表
            </h2>
          </CardTitle>
          <CardDescription>公共账号池默认优先使用匹配的试用账号。没有可用试用时，任务可使用正式订阅账号的积分。</CardDescription>
          <CardAction>
            {accounts.data && (
              <span className="text-sm text-muted-foreground">{number(rows.length)} 个账号</span>
            )}
          </CardAction>
        </CardHeader>
        {accounts.data ? (
          rows.length ? (
            <div className="min-w-0 px-4 sm:px-6">
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>账号</TableHead>
                    <TableHead>套餐</TableHead>
                    <TableHead>试用到期时间</TableHead>
                    <TableHead>账号状态</TableHead>
                    <TableHead>进行中任务</TableHead>
                    <TableHead>操作</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {rows.map((a) => (
                    <TableRow key={a.id}>
                      <TableCell>
                        <p className="font-medium">{accountName(a)}</p>
                        {a.email && a.email !== accountName(a) && (
                          <p className="text-xs text-muted-foreground">{a.email}</p>
                        )}
                      </TableCell>
                      <TableCell>
                        {accountPlanLabel(a) || '—'}
                        {a.subscription_trial_source === 'manual' && a.subscription_trial && (
                          <p className="text-xs text-muted-foreground">管理员标记</p>
                        )}
                      </TableCell>
                      <TableCell className="text-xs">
                        {(a.subscription_trial || !!a.subscription_trial_expires_at) && (
                          <p>订阅 · {trialExpiryLabel(a.subscription_trial_expires_at)}</p>
                        )}
                        {(a.mcp_trial || !!a.trial_expires_at) && (
                          <p>MCP · {trialExpiryLabel(a.trial_expires_at)}</p>
                        )}
                        {!a.subscription_trial && !a.subscription_trial_expires_at && !a.mcp_trial && !a.trial_expires_at && '—'}
                      </TableCell>
                      <TableCell>
                        <AccountSchedule account={a} />
                      </TableCell>
                      <TableCell className="text-sm tabular-nums">{number(a.active)}</TableCell>
                      <TableCell>
                        <div className="flex items-center gap-1">
                          <Button
                            size="sm"
                            variant="ghost"
                            onClick={() => openAccount(a.id, !!a.onboarding || a.id === pendingID)}
                            disabled={!!busy}
                          >
                            {a.onboarding || a.id === pendingID
                              ? '查看授权'
                              : a.status === 'workspace_required'
                                ? '选择工作区'
                                : '管理账号'}
                          </Button>
                          {!a.onboarding && a.id !== pendingID && (
                            <Button
                              size="sm"
                              variant="ghost"
                              onClick={() => start(a.id)}
                              disabled={!!busy}
                            >
                              <KeyRound />
                              重新授权
                            </Button>
                          )}
                          {a.deletable && (
                            <Button
                              size="sm"
                              variant="ghost"
                              className="text-destructive"
                              onClick={() => {
                                setError('')
                                setRemoving(a)
                              }}
                              disabled={!!busy}
                            >
                              <Trash2 />
                              删除
                            </Button>
                          )}
                        </div>
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </div>
          ) : (
            <Empty
              title="尚未添加账号"
              description="点击「添加账号」获取 Higgsfield 官方登录链接。"
              icon={UsersRound}
            />
          )
        ) : (
          accounts.loading && <Loading />
        )}
      </Card>
      <Dialog
        open={!!selected || starting || customizingProxy}
        onOpenChange={(open) => {
          if (!open) closePanel()
        }}
      >
        <DialogContent className="max-h-[90svh] overflow-y-auto">
          <DialogHeader>
            <DialogTitle>
              {customizingProxy
                ? '新账号代理'
                : starting
                  ? '连接 Higgsfield'
                  : selectedRow ? accountName(selectedRow) : '管理账号'}
            </DialogTitle>
            <DialogDescription>
              {customizingProxy
                ? '选择此次登录和后续 MCP 请求使用的代理。'
                : starting
                  ? '正在获取官方登录链接。'
                  : '查看账号授权状态、积分与计费工作区。'}
            </DialogDescription>
          </DialogHeader>
          {customizingProxy ? (
            <ProxyForm busy={!!busy} onSave={(proxy) => start(undefined, proxy)} />
          ) : starting ? (
            <p role="status" className="flex items-center gap-2 text-sm">
              <LoaderCircle className="size-4 animate-spin" />
              正在启动授权…
            </p>
          ) : (
            selected && (
              <AccountDetailPanel
                key={selected.serial}
                selected={selected}
                busy={!!busy}
                error={error}
                start={start}
                cancel={cancel}
                onFlow={onFlow}
                onGone={onGone}
                refreshAccounts={refreshAccounts}
              />
            )
          )}
        </DialogContent>
      </Dialog>
      <AlertDialog
        open={!!removing}
        onOpenChange={(open) => {
          if (!open && !operation.current) {
            setRemoving(null)
            setError('')
          }
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>删除账号</AlertDialogTitle>
            <AlertDialogDescription>
              确认从此网关删除 {removing ? accountName(removing) : ''}{' '}
              及其本地授权？删除后该账号将停止接收任务。
            </AlertDialogDescription>
          </AlertDialogHeader>
          {error && <ErrorBox message={error} />}
          <AlertDialogFooter>
            <AlertDialogCancel disabled={!!busy}>保留账号</AlertDialogCancel>
            <Button variant="destructive" disabled={!!busy} onClick={remove}>
              {busy === 'delete' ? '正在删除…' : '确认删除'}
            </Button>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </>
  )
}
