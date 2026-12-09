import { useEffect, useState, type FormEvent } from 'react'
import { Search } from 'lucide-react'
import { Empty, ErrorBox, Loading, More, Pager } from '@/components/common'
import { AccountSchedule } from '@/components/account-schedule'
import { Button } from '@/components/ui/button'
import {
  Card,
  CardAction,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { useResource } from '@/hooks/use-resource'
import { query, type AccountLoads as LoadPage } from '@/lib/api'
import { accountName, number } from '@/lib/display'

export function AccountLoads({ refreshToken }: { refreshToken: number }) {
  const [input, setInput] = useState('')
  const [search, setSearch] = useState('')
  const [page, setPage] = useState(1)
  const result = useResource<LoadPage>(
    '/account-loads?' + query({ q: search, page, limit: 5 }),
    30000,
    refreshToken,
  )
  const data = result.data
  useEffect(() => {
    if (data && page > 1 && data.items.length === 0)
      setPage(Math.max(1, Math.ceil(data.total / data.limit)))
  }, [page, data])
  function filter(e: FormEvent) {
    e.preventDefault()
    setPage(1)
    setSearch(input.trim())
  }
  return (
    <Card className="min-w-0 gap-4">
      <CardHeader>
        <CardTitle>
          <h2>账号负载</h2>
        </CardTitle>
        <CardDescription>按在途任务数从高到低排列</CardDescription>
        <CardAction>
          <More to="accounts">管理</More>
        </CardAction>
      </CardHeader>
      <CardContent className="space-y-3">
        {data && (
          <dl className="grid grid-cols-2 gap-2 rounded-md bg-muted px-3 py-2 text-xs text-muted-foreground">
            <div>
              <dt>全局并发</dt>
              <dd className="mt-1 text-sm font-medium tabular-nums text-foreground">
                {number(data.total_active)} / {number(data.global_limit)}
              </dd>
            </div>
            <div>
              <dt>就绪账号 / 全部</dt>
              <dd className="mt-1 text-sm font-medium tabular-nums text-foreground">
                {number(data.ready_accounts)} / {number(data.total_accounts)}
              </dd>
            </div>
          </dl>
        )}
        <form className="flex items-center gap-2" onSubmit={filter}>
          <Input
            type="search"
            aria-label="搜索账号负载"
            placeholder="按姓名、邮箱或账号 ID 搜索"
            value={input}
            onChange={(e) => setInput(e.target.value)}
          />
          <Button size="icon" variant="outline" type="submit" aria-label="搜索账号负载">
            <Search />
          </Button>
        </form>
        {result.error && <ErrorBox message={result.error} retry={result.refresh} />}
        {data ? (
          data.items.length ? (
            <div>
              <div
                aria-hidden="true"
                className="grid grid-cols-[minmax(0,1fr)_4.25rem_4rem] gap-2 border-b pb-2 text-xs text-muted-foreground"
              >
                <span>账号</span>
                <span>状态</span>
                <span className="text-end">在途 / 上限</span>
              </div>
              <ul aria-label="账号负载排名" className="divide-y">
                {data.items.map((a) => (
                  <li
                    key={a.id}
                    className="grid min-h-10 grid-cols-[minmax(0,1fr)_4.25rem_4rem] items-center gap-2 py-2"
                  >
                    <p className="truncate text-sm font-medium" title={a.email || accountName(a)}>
                      {accountName(a)}
                    </p>
                    <AccountSchedule account={a} />
                    <span
                      className="text-end text-sm tabular-nums"
                      title="在途任务 / 单账号并发上限"
                    >
                      {number(a.active)} / {number(data.per_account)}
                    </span>
                  </li>
                ))}
              </ul>
            </div>
          ) : (
            <Empty
              title={search ? '未找到匹配账号' : '尚未添加账号'}
              description={
                search ? '请更换姓名、邮箱或账号 ID 查询。' : '添加并授权账号后，就可以在这里查看负载。'
              }
            />
          )
        ) : (
          result.loading && <Loading />
        )}
      </CardContent>
      {data && <Pager {...data} onPage={setPage} />}
    </Card>
  )
}
