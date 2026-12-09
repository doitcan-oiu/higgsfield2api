import { useEffect, useState, type FormEvent } from 'react'
import { CircleAlert, CircleX, Info, RefreshCw, ScrollText, Search, Trash2 } from 'lucide-react'
import { Empty, ErrorBox, Loading, PageIntro, Pager } from '@/components/common'
import { Badge } from '@/components/ui/badge'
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
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { useResource } from '@/hooks/use-resource'
import { errorMessage, query, request, type Account, type LogEntry, type Page } from '@/lib/api'
import { accountName, dateTime, levelLabels, logCredits } from '@/lib/display'

const severity = {
  info: {
    icon: Info,
    style:
      'border-sky-200 bg-sky-50 text-sky-800 dark:border-sky-800 dark:bg-sky-950 dark:text-sky-200',
  },
  warn: {
    icon: CircleAlert,
    style:
      'border-amber-300 bg-amber-50 text-amber-900 dark:border-amber-700 dark:bg-amber-950 dark:text-amber-200',
  },
  error: {
    icon: CircleX,
    style:
      'border-red-300 bg-red-50 text-red-800 dark:border-red-800 dark:bg-red-950 dark:text-red-200',
  },
}
function LogLevel({ level }: { level: LogEntry['level'] }) {
  const { icon: Icon, style } = severity[level] || severity.info
  return (
    <Badge variant="outline" className={style}>
      <Icon aria-hidden />
      {levelLabels[level] || level}
    </Badge>
  )
}

export function Logs() {
  const [search, setSearch] = useState(''),
    [input, setInput] = useState('')
  const [level, setLevel] = useState(''),
    [account, setAccount] = useState('')
  const [page, setPage] = useState(1)
  const [selected, setSelected] = useState<number[]>([])
  const [targets, setTargets] = useState<LogEntry[] | null>(null)
  const [busy, setBusy] = useState(false),
    [failure, setFailure] = useState(''),
    [notice, setNotice] = useState('')
  const resource = useResource<Page<LogEntry>>(
    '/logs?' + query({ q: search, level, account, page, limit: 20 }),
    15000,
  )
  const accounts = useResource<{ items: Account[] }>('/accounts')
  const items = resource.data?.items || []
  const chosen = items.filter((item) => selected.includes(item.id))
  const all = items.length > 0 && chosen.length === items.length
  const lastPage = resource.data
    ? Math.max(1, Math.ceil(resource.data.total / resource.data.limit))
    : null

  useEffect(() => {
    if (lastPage !== null && page > lastPage) {
      setPage(lastPage)
      setSelected([])
    }
  }, [lastPage, page])

  function changePage(next: number) {
    setSelected([])
    setPage(next)
    setNotice('')
  }
  function searchLogs(e: FormEvent) {
    e.preventDefault()
    setSearch(input.trim())
    changePage(1)
  }
  function confirm(rows: LogEntry[]) {
    if (!rows.length) return
    setTargets(rows)
    setNotice('')
    setFailure('')
  }
  async function remove() {
    if (!targets || busy) return
    const ids = targets.map((item) => item.id)
    setBusy(true)
    setFailure('')
    try {
      const result =
        ids.length === 1
          ? await request<{ deleted: number }>('/logs/' + ids[0], 'DELETE')
          : await request<{ deleted: number }>('/logs/delete', 'POST', { ids })
      setTargets(null)
      setSelected((current) => current.filter((id) => !ids.includes(id)))
      setNotice(result.deleted ? '已删除 ' + result.deleted + ' 条日志。' : '所选日志已不存在。')
      resource.refresh()
    } catch (error) {
      setFailure(errorMessage(error))
    } finally {
      setBusy(false)
    }
  }
  return (
    <>
      <PageIntro title="事件日志" description="追踪网关运行事件、调度操作与异常记录。">
        <Button variant="outline" onClick={resource.refresh}>
          <RefreshCw />
          刷新
        </Button>
      </PageIntro>
      <Card className="min-w-0">
        <CardHeader>
          <CardTitle>
            <h2 className="flex items-center gap-2 [&_svg]:size-4">
              <ScrollText />
              日志记录
            </h2>
          </CardTitle>
        </CardHeader>
        <form className="flex flex-wrap items-center gap-2 px-6" onSubmit={searchLogs}>
          <div className="relative min-w-36 flex-1 sm:max-w-72 [&_svg]:pointer-events-none [&_svg]:absolute [&_svg]:start-3 [&_svg]:top-1/2 [&_svg]:-translate-y-1/2 [&_svg]:text-muted-foreground [&_input]:ps-9">
            <Search size={15} />
            <Input
              aria-label="搜索日志"
              placeholder="搜索事件或消息"
              value={input}
              onChange={(e) => setInput(e.target.value)}
            />
          </div>
          <Button variant="outline" type="submit">
            搜索
          </Button>
          <Select
            value={level || '__all__'}
            onValueChange={(v) => {
              setLevel(v === '__all__' ? '' : v)
              changePage(1)
            }}
          >
            <SelectTrigger aria-label="日志级别">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="__all__">全部级别</SelectItem>
              {Object.entries(levelLabels).map(([k, v]) => (
                <SelectItem key={k} value={k}>
                  {v}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <Select
            value={account || '__all__'}
            onValueChange={(v) => {
              setAccount(v === '__all__' ? '' : v)
              changePage(1)
            }}
          >
            <SelectTrigger aria-label="日志账号" className="max-w-64">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="__all__">全部账号</SelectItem>
              {accounts.data?.items.map((a) => (
                <SelectItem key={a.id} value={a.id}>
                  {accountName(a)}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          {chosen.length > 0 && (
            <Button type="button" variant="destructive" onClick={() => confirm(chosen)}>
              <Trash2 />
              删除所选（{chosen.length}）
            </Button>
          )}
        </form>
        {notice && (
          <p role="status" className="px-6 text-sm text-muted-foreground">
            {notice}
          </p>
        )}
        {resource.error && <ErrorBox message={resource.error} retry={resource.refresh} />}
        {resource.data ? (
          <>
            {items.length ? (
              <div className="min-w-0 px-4 sm:px-6">
                <Table className="[&_td_p]:mt-1 [&_td_p]:max-w-xl [&_td_p]:break-words [&_td_p]:whitespace-normal [&_td_p]:text-muted-foreground">
                  <TableHeader>
                    <TableRow>
                      <TableHead className="w-9">
                        <Checkbox
                          aria-label="选择本页全部日志"
                          className="data-[state=indeterminate]:border-primary data-[state=indeterminate]:bg-primary data-[state=indeterminate]:text-primary-foreground data-[state=indeterminate]:[&_svg]:hidden data-[state=indeterminate]:[&>span]:before:h-0.5 data-[state=indeterminate]:[&>span]:before:w-2 data-[state=indeterminate]:[&>span]:before:bg-current"
                          checked={all ? true : chosen.length ? 'indeterminate' : false}
                          onCheckedChange={(v) =>
                            setSelected(v === true ? items.map((item) => item.id) : [])
                          }
                        />
                      </TableHead>
                      <TableHead>时间</TableHead>
                      <TableHead>级别</TableHead>
                      <TableHead>事件与消息</TableHead>
                      <TableHead>账号 / 任务</TableHead>
                      <TableHead className="text-end">任务实际消耗</TableHead>
                      <TableHead>
                        <span className="sr-only">日志操作</span>
                      </TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {items.map((item) => (
                      <TableRow
                        key={item.id}
                        data-state={selected.includes(item.id) ? 'selected' : undefined}
                      >
                        <TableCell>
                          <Checkbox
                            aria-label={'选择日志 #' + item.id}
                            checked={selected.includes(item.id)}
                            onCheckedChange={(v) =>
                              setSelected((current) =>
                                v === true
                                  ? [...new Set([...current, item.id])]
                                  : current.filter((id) => id !== item.id),
                              )
                            }
                          />
                        </TableCell>
                        <TableCell className="font-mono text-xs tabular-nums">
                          {dateTime(item.time)}
                        </TableCell>
                        <TableCell>
                          <LogLevel level={item.level} />
                        </TableCell>
                        <TableCell>
                          <code>{item.event}</code>
                          <p>{item.message}</p>
                        </TableCell>
                        <TableCell>
                          {item.account_id ? (
                            <span className="font-mono text-xs">{item.account_id}</span>
                          ) : (
                            '—'
                          )}
                          {item.job_id && <p className="font-mono text-xs">{item.job_id}</p>}
                        </TableCell>
                        <TableCell className="text-end tabular-nums">{logCredits(item)}</TableCell>
                        <TableCell className="text-end">
                          <Button
                            size="icon"
                            variant="ghost"
                            aria-label={'删除日志 #' + item.id}
                            title="删除日志"
                            onClick={() => confirm([item])}
                          >
                            <Trash2 className="size-4 text-muted-foreground" />
                          </Button>
                        </TableCell>
                      </TableRow>
                    ))}
                  </TableBody>
                </Table>
              </div>
            ) : (
              <Empty
                icon={ScrollText}
                title="暂无日志"
                description={
                  search || level || account
                    ? '更改筛选项后可以重新查询。'
                    : '网关记录的运行事件将在这里显示。'
                }
              />
            )}
            <Pager {...resource.data} onPage={changePage} />
          </>
        ) : (
          resource.loading && <Loading />
        )}
      </Card>
      <Dialog
        open={!!targets}
        onOpenChange={(open) => {
          if (!open && !busy) setTargets(null)
        }}
      >
        <DialogContent showCloseButton={!busy}>
          <DialogHeader>
            <DialogTitle>删除 {targets?.length} 条日志？</DialogTitle>
            <DialogDescription>以下日志将被永久删除。</DialogDescription>
          </DialogHeader>
          <ul className="max-h-48 space-y-1 overflow-y-auto rounded-md border bg-muted/40 p-3 text-sm">
            {targets?.map((entry) => (
              <li key={entry.id} className="flex gap-2">
                <span className="font-mono text-xs text-muted-foreground">#{entry.id}</span>
                <span className="break-all">{entry.event}</span>
              </li>
            ))}
          </ul>
          {failure && <ErrorBox message={failure} />}
          <DialogFooter>
            <Button variant="outline" disabled={busy} onClick={() => setTargets(null)}>
              取消
            </Button>
            <Button variant="destructive" disabled={busy} onClick={() => void remove()}>
              {busy ? '正在删除…' : '确认删除'}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  )
}
