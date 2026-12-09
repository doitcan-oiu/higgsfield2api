import { useResource } from '@/hooks/use-resource'
import { ErrorBox, Loading } from '@/components/common'
import { Button } from '@/components/ui/button'
import type { Job } from '@/lib/api'

interface Exchange {
  request: Record<string, unknown> | null
  response: Record<string, unknown> | null
  status_response: Record<string, unknown> | null
}

export function JobExchange({ job }: { job: Job }) {
  const active = job.status === 'queued' || job.status === 'in_progress'
  const { data, error, loading, refresh } = useResource<Exchange>(
    '/jobs/' + encodeURIComponent(job.id) + '/exchange', active ? 15000 : 0, job.completed_at,
  )
  const fields = data && [
    { title: '提交请求', value: data.request },
    { title: '提交响应', value: data.response },
    ...(job.kind === 'video' ? [{ title: '终态查询响应', value: data.status_response }] : []),
  ]
  return (
    <section aria-label="请求与响应" className="min-w-0 space-y-3 border-t pt-4">
      <div className="flex items-center justify-between gap-2">
        <h3 className="text-sm font-semibold">请求与响应</h3>
        {fields?.some(({ value }) => !value) && <Button variant="ghost" size="sm" onClick={refresh}>刷新快照</Button>}
      </div>
      {error && <ErrorBox message={error} retry={refresh} />}
      {!data && loading && <Loading />}
      {fields && (fields.every(({ value }) => !value) ? (
        <p className="text-sm text-muted-foreground">暂无快照。启用记录前的历史任务只保留了任务摘要。</p>
      ) : (
        fields.map(({ title, value }) => (
          <details key={title} className="min-w-0 rounded-md border p-3" open={title !== '终态查询响应'}>
            <summary className="cursor-pointer text-sm font-medium">{title} · JSON（已脱敏）</summary>
            {value
              ? <pre className="mt-2 max-h-64 overflow-auto whitespace-pre-wrap break-all rounded-md bg-muted p-3 font-mono text-xs">{JSON.stringify(value, null, 2)}</pre>
              : <p className="mt-2 text-sm text-muted-foreground">
                  {title === '终态查询响应' ? '客户端查询到任务终态后会记录该次响应。' : '暂无记录'}
                </p>}
          </details>
        ))
      ))}
    </section>
  )
}
