import { Choice } from '@/components/choice'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { useEffect, useRef, useState, type FormEvent } from 'react'
import { Check, ChevronRight, Copy, ExternalLink, Link2, ListChecks, RefreshCw, Search, Trash2 } from 'lucide-react'
import { Badge, Empty, ErrorBox, Loading, PageIntro, Pager } from '@/components/common'
import { Button } from '@/components/ui/button'
import { Card, CardHeader, CardTitle } from '@/components/ui/card'
import { Checkbox } from '@/components/ui/checkbox'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { useResource } from '@/hooks/use-resource'
import {
  ApiError,
  errorMessage,
  jobPreviewURL,
  query,
  request,
  type Account,
  type Job,
  type JobKind,
  type Page,
} from '@/lib/api'
import { accountName, dateTime, jobCredits, jobDuration, jobLabels, modelName } from '@/lib/display'
import { JobExchange } from './job-exchange'
const kindLabels = { image: '图片任务', video: '视频任务' } as const

interface JobMedia {
  status: 'off' | 'available' | 'pending' | 'retrying' | 'ready'
  backend?: 'local' | 's3'
  attempts: number
  message?: string
}

interface ShareLink {
  url: string
  expires_at?: number
}

const archiveLabels: Record<JobMedia['status'], string> = {
  off: '当前类型的媒体代理已关闭',
  available: '尚未保存，可生成分享链接',
  pending: '正在保存文件',
  retrying: '文件保存失败，等待重试',
  ready: '文件已保存',
}

function JobShare({ jobID }: { jobID: string }) {
  const path = '/jobs/' + encodeURIComponent(jobID)
  const media = useResource<JobMedia>(path + '/media', 10000)
  const [link, setLink] = useState<ShareLink | null>(null)
  const [busy, setBusy] = useState(false)
  const [message, setMessage] = useState('')
  const [copyHint, setCopyHint] = useState('')
  const input = useRef<HTMLInputElement>(null)
  async function share() {
    setBusy(true)
    setMessage('')
    setCopyHint('')
    try {
      const result = await request<ShareLink>(path + '/share', 'POST')
      setLink(result)
    } catch (e) {
      setMessage(errorMessage(e))
    } finally {
      media.refresh()
      setBusy(false)
    }
  }
  async function copy() {
    if (!link) return
    try {
      await navigator.clipboard.writeText(link.url)
      setCopyHint('链接已复制')
    } catch {
      input.current?.focus()
      input.current?.select()
      setCopyHint('链接已选中，可以手动复制。')
    }
  }
  return (
    <section aria-label="媒体分享" className="space-y-3 border-t pt-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div>
          <h3 className="text-sm font-semibold">媒体分享</h3>
          {media.data && (
            <p className="mt-1 text-xs text-muted-foreground">
              {archiveLabels[media.data.status]}
              {media.data.status === 'ready' &&
                media.data.backend &&
                (media.data.backend === 'local' ? ' · 本地存储' : ' · 对象存储')}
            </p>
          )}
        </div>
        {media.data && media.data.status !== 'off' && (
          <Button variant="outline" size="sm" onClick={share} disabled={busy}>
            <Link2 />
            {busy ? '正在获取…' : link ? '重新获取链接' : '获取分享链接'}
          </Button>
        )}
      </div>
      {media.data?.status === 'retrying' && (
        <p className="text-xs text-muted-foreground">
          已失败 {media.data.attempts} 次{media.data.message && ' · ' + media.data.message}
        </p>
      )}
      {media.error && <ErrorBox message={media.error} retry={media.refresh} />}
      {message && <ErrorBox message={message} />}
      {link && (
        <>
          <div className="flex items-center gap-2">
            <Input
              ref={input}
              aria-label="媒体分享链接"
              readOnly
              value={link.url}
              onFocus={(e) => e.target.select()}
            />
            <Button variant="outline" size="sm" onClick={copy}>
              <Copy />
              复制
            </Button>
          </div>
          <p role="status" className="text-xs text-muted-foreground">
            {copyHint || (link.expires_at ? '有效至 ' + dateTime(link.expires_at) : '公开直链，无固定到期时间。')}
          </p>
        </>
      )}
    </section>
  )
}

function jobSpec(job: Job) {
  if (job.kind === 'video') return job.size + ' · ' + job.seconds + ' 秒'
  return job.size === 'auto' ? '自动' : job.size
}

function JobResultLink({ jobID }: { jobID: string }) {
  const href = new URL(jobPreviewURL(jobID), window.location.origin).href
  const input = useRef<HTMLInputElement>(null)
  const [copyHint, setCopyHint] = useState('')
  async function copy() {
    try {
      await navigator.clipboard.writeText(href)
      setCopyHint('成品链接已复制。')
    } catch {
      input.current?.focus()
      input.current?.select()
      setCopyHint('链接已选中，可以手动复制。')
    }
  }
  return (
    <section aria-label="成品链接" className="min-w-0 space-y-2">
      <h3 className="text-sm font-semibold">成品链接</h3>
      <Input
        ref={input}
        aria-label="成品链接"
        readOnly
        value={href}
        onFocus={(e) => e.currentTarget.select()}
        className="font-mono text-xs"
      />
      <div className="flex flex-wrap items-center gap-2">
        <Button asChild variant="outline" size="sm">
          <a href={href} target="_blank" rel="noopener noreferrer"><ExternalLink />打开链接</a>
        </Button>
        <Button type="button" variant="outline" size="sm" onClick={copy}>
          <Copy />复制链接
        </Button>
      </div>
      <p role="status" className="text-xs text-muted-foreground">
        {copyHint || '打开链接时加载成品，访问需要登录管理台。'}
      </p>
    </section>
  )
}

export function JobsTable({
  items,
  kind,
  selection,
  emptyText = '任务进入网关后会显示在这里。',
}: {
  items: Job[]
  kind?: JobKind
  selection?: {
    ids: string[]
    onChange: (ids: string[]) => void
    onDelete: (ids: string[]) => void
    busy: boolean
  }
  emptyText?: string
}) {
  const [selected, setSelected] = useState<Job | null>(null),
    [copied, setCopied] = useState(false)
  function show(job: Job) {
    setSelected(job)
    setCopied(false)
  }
  async function copy() {
    if (!selected) return
    try {
      await navigator.clipboard.writeText(selected.id)
      setCopied(true)
    } catch {
      setCopied(false)
    }
  }
  if (!items.length)
    return (
      <Empty
        icon={ListChecks}
        title={kind ? `暂无${kindLabels[kind]}` : '暂无生成任务'}
        description={emptyText}
      />
    )
  const current = items.find((j) => j.id === selected?.id) || selected
  const removable = items.filter((job) => job.status === 'completed' || job.status === 'failed')
  const checkedCount = selection ? removable.filter((job) => selection.ids.includes(job.id)).length : 0
  return (
    <>
      <div className="min-w-0 px-4 sm:px-6">
        <Table>
          <TableHeader>
            <TableRow>
              {selection && <TableHead className="w-10">
                <Checkbox aria-label="选择本页所有已结束任务" disabled={selection.busy || !removable.length}
                  checked={checkedCount > 0 && (checkedCount === removable.length || 'indeterminate')}
                  onCheckedChange={(v) => selection.onChange(v === true ? removable.map((j) => j.id) : [])} />
              </TableHead>}
              <TableHead>任务 ID</TableHead>
              <TableHead>
                {kind === 'image' ? '图片尺寸' : kind === 'video' ? '视频规格' : '类型'}
              </TableHead>
              <TableHead>模型</TableHead>
              <TableHead>执行账号</TableHead>
              <TableHead>状态</TableHead>
              <TableHead className="text-end" title="从任务创建起算，包含排队时间">生成耗时</TableHead>
              <TableHead className="text-end">实际消耗</TableHead>
              <TableHead>创建时间</TableHead>
              <TableHead>
                <span className="sr-only">查看详情</span>
              </TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {items.map((j) => (
              <TableRow key={j.id}>
                {selection && <TableCell>
                  <Checkbox aria-label={'选择任务 ' + j.id} checked={selection.ids.includes(j.id)}
                    disabled={selection.busy || j.status === 'queued' || j.status === 'in_progress'}
                    onCheckedChange={(v) => selection.onChange(v === true
                      ? [...selection.ids, j.id] : selection.ids.filter((id) => id !== j.id))} />
                </TableCell>}
                <TableCell>
                  <Button
                    variant="link"
                    size="sm"
                    className="h-auto px-0 font-mono text-xs"
                    onClick={() => show(j)}
                    title={j.id}
                  >
                    {j.id.length > 20 ? j.id.slice(0, 14) + '…' + j.id.slice(-4) : j.id}
                  </Button>
                </TableCell>
                <TableCell className="tabular-nums">
                  {kind ? jobSpec(j) : j.kind === 'image' ? '图片' : '视频'}
                </TableCell>
                <TableCell>{modelName(j.model)}</TableCell>
                <TableCell>
                  <span className="font-mono text-xs">{j.account_id}</span>
                </TableCell>
                <TableCell>
                  <Badge value={j.status}>{jobLabels[j.status] || j.status}</Badge>
                </TableCell>
                <TableCell className="text-end tabular-nums">{jobDuration(j)}</TableCell>
                <TableCell className="text-end tabular-nums">{jobCredits(j)}</TableCell>
                <TableCell className="font-mono text-xs tabular-nums">
                  {dateTime(j.created_at, true)}
                </TableCell>
                <TableCell>
                  <Button
                    variant="ghost"
                    size="icon"
                    className="size-8"
                    onClick={() => show(j)}
                    aria-label={'查看任务 ' + j.id}
                  >
                    <ChevronRight size={16} />
                  </Button>
                  {selection && <Button variant="ghost" size="icon" className="size-8 text-destructive"
                    disabled={selection.busy || j.status === 'queued' || j.status === 'in_progress'}
                    aria-label={'删除任务 ' + j.id} onClick={() => selection.onDelete([j.id])}>
                    <Trash2 size={16} />
                  </Button>}
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      </div>
      <Dialog
        open={!!current}
        onOpenChange={(o) => {
          if (!o) setSelected(null)
        }}
      >
        <DialogContent className="max-h-[90svh] overflow-y-auto sm:max-w-2xl">
          <DialogHeader>
            <DialogTitle>任务详情</DialogTitle>
            <DialogDescription>查看任务结果、模型参数和执行账号。</DialogDescription>
          </DialogHeader>
          {current && (
            <>
              {current.status === 'completed' && <JobResultLink key={current.id} jobID={current.id} />}
              <div className="flex items-center justify-between gap-2 rounded-md bg-muted p-3 text-sm [&_code]:break-all">
                <code>{current.id}</code>
                <Button
                  variant="ghost"
                  size="icon"
                  className="size-8"
                  title={copied ? '已复制' : '复制任务 ID'}
                  aria-label="复制任务 ID"
                  onClick={copy}
                >
                  {copied ? <Check size={16} /> : <Copy size={16} />}
                </Button>
              </div>
              <dl className="grid grid-cols-2 gap-x-4 gap-y-3 rounded-md border p-4 text-sm [&_dd]:mt-1 [&_dd]:break-all [&_dt]:text-xs [&_dt]:text-muted-foreground">
                {[
                  ['项目', current.owner_id],
                  ['账号', current.account_id],
                  ['模型', modelName(current.model)],
                  [current.kind === 'image' ? '图片尺寸' : '视频规格', jobSpec(current)],
                  ['状态', jobLabels[current.status] || current.status],
                  ['实际消耗', jobCredits(current)],
                  ['进度', current.progress + '%'],
                  ['创建时间', dateTime(current.created_at)],
                  ['结束时间', dateTime(current.completed_at)],
                  ['生成耗时', jobDuration(current)],
                ].map(([k, v]) => (
                  <div key={k}>
                    <dt>{k}</dt>
                    <dd>{v}</dd>
                  </div>
                ))}
              </dl>
              {current.error && <ErrorBox message={current.error} />}
              <JobExchange key={current.id} job={current} />
              {current.status === 'completed' && <JobShare key={current.id} jobID={current.id} />}
            </>
          )}
        </DialogContent>
      </Dialog>
    </>
  )
}
export function ImageJobs() {
  return <Jobs kind="image" />
}
export function VideoJobs() {
  return <Jobs kind="video" />
}

function Jobs({ kind }: { kind: JobKind }) {
  const [status, setStatus] = useState(''),
    [account, setAccount] = useState(''),
    [input, setInput] = useState(''),
    [search, setSearch] = useState(''),
    [page, setPage] = useState(1)
  const [selectedIDs, setSelectedIDs] = useState<string[]>([])
  const [targets, setTargets] = useState<string[]>([])
  const [deleting, setDeleting] = useState(false)
  const [deleteNotice, setDeleteNotice] = useState('')
  const [deleteErrors, setDeleteErrors] = useState<string[]>([])
  const resource = useResource<Page<Job>>(
    '/jobs?' + query({ kind, status, account, q: search, page, limit: 20 }),
    15000,
  )
  const accounts = useResource<{ items: Account[] }>('/accounts')
  const visibleSelection = resource.data?.items.filter((j) => selectedIDs.includes(j.id)).map((j) => j.id) ?? []
  const lastPage = resource.data && Math.max(1, Math.ceil(resource.data.total / resource.data.limit))
  useEffect(() => {
    if (lastPage && page > lastPage) {
      setPage(lastPage)
      setSelectedIDs([])
    }
  }, [lastPage, page])
  function changePage(next: number) {
    setSelectedIDs([])
    setDeleteErrors([])
    setDeleteNotice('')
    setPage(next)
  }
  async function remove() {
    if (!targets.length || deleting) return
    setDeleting(true)
    setDeleteNotice('')
    setDeleteErrors([])
    const failed: string[] = [], errors: string[] = []
    let deleted = 0, missing = 0
    for (const id of targets) {
      try {
        await request<void>('/jobs/' + encodeURIComponent(id), 'DELETE')
        deleted++
      } catch (err) {
        if (err instanceof ApiError && err.status === 404) {
          missing++
        } else {
          failed.push(id)
          errors.push(id + ' · ' + errorMessage(err))
        }
      }
    }
    setSelectedIDs((ids) => ids.filter((id) => !targets.includes(id) || failed.includes(id)))
    setDeleteNotice([
      deleted > 0 && '已删除 ' + deleted + ' 条任务日志。',
      missing > 0 && missing + ' 条任务日志已不存在。',
      failed.length > 0 && failed.length + ' 条删除失败。',
    ].filter(Boolean).join(' '))
    setDeleteErrors(errors)
    setTargets([])
    setDeleting(false)
    resource.refresh()
  }
  function submit(e: FormEvent) {
    e.preventDefault()
    changePage(1)
    setSearch(input.trim())
  }
  return (
    <>
      <PageIntro
        title={kindLabels[kind]}
        description={
          kind === 'image'
            ? '查看图片生成和编辑记录、尺寸及执行结果。'
            : '查看视频生成进度、时长及执行结果。'
        }
      >
        <Button variant="outline" onClick={resource.refresh}>
          <RefreshCw />
          刷新
        </Button>
      </PageIntro>
      <Card className="min-w-0">
        <CardHeader>
          <CardTitle>
            <h2 className="flex items-center gap-2 [&_svg]:size-4">
              <ListChecks size={18} />
              任务列表
            </h2>
          </CardTitle>
        </CardHeader>
        <form className="flex flex-wrap items-center gap-2 px-6" onSubmit={submit}>
          <div className="relative min-w-36 flex-1 sm:max-w-72 [&_svg]:pointer-events-none [&_svg]:absolute [&_svg]:start-3 [&_svg]:top-1/2 [&_svg]:-translate-y-1/2 [&_svg]:text-muted-foreground [&_input]:ps-9">
            <Search size={15} />
            <Input
              aria-label="搜索任务"
              placeholder="按任务 ID 或模型搜索"
              value={input}
              onChange={(e) => setInput(e.target.value)}
            />
          </div>
          <Button variant="outline" type="submit">
            搜索
          </Button>
          <Choice
            label="任务状态"
            value={status || '*'}
            onChange={(v) => {
              setStatus(v === '*' ? '' : v)
              changePage(1)
            }}
            options={[
              { value: '*', label: '全部状态' },
              ...Object.entries(jobLabels).map(([value, label]) => ({ value, label })),
            ]}
          />
          <Choice
            label="执行账号"
            value={account || '*'}
            onChange={(v) => {
              setAccount(v === '*' ? '' : v)
              changePage(1)
            }}
            options={[
              { value: '*', label: '全部账号' },
              ...(accounts.data?.items || []).map((a) => ({ value: a.id, label: accountName(a) })),
            ]}
          />
          <Button variant="outline" type="button" disabled={!visibleSelection.length || deleting}
            onClick={() => setTargets(visibleSelection)}>
            <Trash2 />删除所选{visibleSelection.length > 0 && '（' + visibleSelection.length + '）'}
          </Button>
        </form>
        {deleteNotice && <p role="status" className="px-6 text-sm">{deleteNotice}</p>}
        {deleteErrors.length > 0 && <ul role="alert" className="space-y-1 break-all px-6 text-sm text-destructive">
          {deleteErrors.map((message) => <li key={message}>{message}</li>)}
        </ul>}
        {resource.error && <ErrorBox message={resource.error} retry={resource.refresh} />}
        {resource.data ? (
          <>
            <JobsTable
              items={resource.data.items ?? []}
              kind={kind}
              selection={{ ids: visibleSelection, onChange: setSelectedIDs, onDelete: setTargets, busy: deleting }}
              emptyText={search || status || account ? '试试更改搜索条件或筛选项。' : undefined}
            />
            <Pager {...resource.data} onPage={changePage} />
          </>
        ) : (
          resource.loading && <Loading />
        )}
      </Card>
      <Dialog open={targets.length > 0} onOpenChange={(open) => { if (!open && !deleting) setTargets([]) }}>
        <DialogContent className="sm:max-w-lg" showCloseButton={!deleting}>
          <DialogHeader>
            <DialogTitle>删除 {targets.length} 条{kind === 'image' ? '图片' : '视频'}任务日志？</DialogTitle>
            <DialogDescription>任务记录、请求与响应快照及关联的归档文件将被永久删除。归档文件包括网关本地文件或对象存储中的成品，已缓存的公网文件可能在缓存过期前仍可访问。</DialogDescription>
          </DialogHeader>
          <ul className="max-h-40 space-y-1 overflow-auto rounded-md bg-muted p-3 font-mono text-xs">
            {targets.map((id) => <li key={id} className="break-all">{id}</li>)}
          </ul>
          <DialogFooter>
            <Button variant="outline" disabled={deleting} onClick={() => setTargets([])}>取消</Button>
            <Button variant="destructive" disabled={deleting} onClick={remove}>{deleting ? '正在删除…' : '确认删除'}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  )
}
