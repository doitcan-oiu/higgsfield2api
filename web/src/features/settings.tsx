import { Label } from '@/components/ui/label'
import { useState, type FormEvent } from 'react'
import { Clock3, Network, Save, SlidersHorizontal } from 'lucide-react'
import { ErrorBox, Loading, PageIntro, Success } from '@/components/common'
import { Button } from '@/components/ui/button'
import { Card, CardHeader, CardTitle, CardDescription, CardContent } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { useResource } from '@/hooks/use-resource'
import { ApiError, errorMessage, request, type Settings as Config } from '@/lib/api'
import { ProxySettings } from './proxy-settings'
import { MediaSettings } from './media-settings'
const numericFields = [
  {
    key: 'max_active_total',
    max: 10000,
    label: '全局任务并发',
    detail: '网关同时执行的图像和视频任务总数。',
    unit: '个',
  },
  {
    key: 'max_active_per_account',
    max: 1024,
    label: '单账号任务并发',
    detail: '每个账号同时执行的图像和视频任务总数上限。',
    unit: '个',
  },
  {
    key: 'poll_seconds',
    max: 3600,
    label: '状态轮询间隔',
    detail: '查询未完成任务状态的时间间隔。',
    unit: '秒',
  },
  {
    key: 'poll_parallelism',
    max: 128,
    label: '全局轮询并发',
    detail: '网关同时向账号发出的状态查询数。',
    unit: '个',
  },
  {
    key: 'poll_per_account',
    max: 64,
    label: '单账号轮询并发',
    detail: '一个账号同时处理的状态查询数。',
    unit: '个',
  },
] as const
function SettingsForm({
  initial,
  onSaved,
  reset,
}: {
  initial: Config
  onSaved: () => void
  reset: () => void
}) {
  const [values, setValues] = useState(
    () =>
      Object.fromEntries(numericFields.map((f) => [f.key, String(initial[f.key])])) as Record<
        (typeof numericFields)[number]['key'],
        string
      >,
  )
  const [error, setError] = useState(''),
    [busy, setBusy] = useState(false),
    [conflict, setConflict] = useState(false)
  const dirty = numericFields.some((f) => String(initial[f.key]) !== values[f.key])
  async function save(e: FormEvent) {
    e.preventDefault()
    if (busy || !dirty) return
    setBusy(true)
    setError('')
    setConflict(false)
    try {
      const body: Record<string, number> = { revision: initial.revision }
      for (const f of numericFields) {
        const v = Number(values[f.key])
        if (!Number.isSafeInteger(v) || v < 1 || v > f.max)
          throw new Error(f.label + '应为 1 到 ' + f.max + ' 之间的整数')
        body[f.key] = v
      }
      await request('/settings', 'PUT', body)
      onSaved()
    } catch (err) {
      setError(errorMessage(err))
      setConflict(err instanceof ApiError && err.status === 409)
    } finally {
      setBusy(false)
    }
  }
  const render = (f: (typeof numericFields)[number]) => (
    <div
      className="mx-6 flex items-center justify-between gap-4 border-b pb-4 last:border-0 last:pb-0 [&_label]:text-sm [&_label]:font-medium [&_p]:mt-1 [&_p]:text-xs [&_p]:text-muted-foreground"
      key={f.key}
    >
      <div>
        <Label htmlFor={f.key}>{f.label}</Label>
        <p>{f.detail}</p>
      </div>
      <div className="flex items-center gap-2 text-xs text-muted-foreground [&_input]:w-20 [&_input]:text-foreground">
        <Input
          id={f.key}
          type="number"
          inputMode="numeric"
          step={1}
          min={1}
          max={f.max}
          required
          value={values[f.key]}
          onChange={(e) => setValues({ ...values, [f.key]: e.target.value })}
        />
        <span>{f.unit}</span>
      </div>
    </div>
  )
  return (
    <form onSubmit={save} className="space-y-4">
      <Card className="min-w-0">
        <CardHeader>
          <CardTitle>
            <h2 className="flex items-center gap-2 [&_svg]:size-4">
              <SlidersHorizontal />
              任务并发
            </h2>
          </CardTitle>
          <CardDescription>调整网关可同时执行的任务数量。</CardDescription>
        </CardHeader>
        {numericFields.slice(0, 2).map(render)}
      </Card>
      <Card className="min-w-0">
        <CardHeader>
          <CardTitle>
            <h2 className="flex items-center gap-2 [&_svg]:size-4">
              <Clock3 />
              状态轮询
            </h2>
          </CardTitle>
          <CardDescription>平衡任务更新频率与账号的查询负载。</CardDescription>
        </CardHeader>
        {numericFields.slice(2).map(render)}
      </Card>

      {error && <ErrorBox message={error} />}
      <div className="flex flex-wrap items-center justify-end gap-3 [&_span]:me-auto [&_span]:text-sm [&_span]:text-muted-foreground">
        <span>{dirty ? '有未保存的更改' : '已加载当前配置'}</span>
        {conflict && (
          <Button variant="outline" type="button" onClick={reset}>
            加载最新配置
          </Button>
        )}
        <Button type="submit" disabled={busy || !dirty}>
          <Save size={16} />
          {busy ? '保存中…' : '保存设置'}
        </Button>
      </div>
    </form>
  )
}
export function Settings() {
  const resource = useResource<Config>('/settings')
  const [saved, setSaved] = useState(false),
    [resetKey, setResetKey] = useState(0)
  function reload() {
    resource.refresh()
    setResetKey((i) => i + 1)
  }
  return (
    <>
      <PageIntro title="调度设置" description="管理媒体存储、MCP 代理、任务并发与轮询频率。" />
      <MediaSettings />
      <Card className="min-w-0">
        <CardHeader>
          <CardTitle>
            <h2 className="flex items-center gap-2">
              <Network className="size-4" />
              全局代理
            </h2>
          </CardTitle>
          <CardDescription>跟随全局的账号会在下次调用 MCP 时使用这里的设置。</CardDescription>
        </CardHeader>
        <CardContent>
          <ProxySettings path="/settings/proxy" global />
        </CardContent>
      </Card>
      {saved && <Success>调度设置已保存。</Success>}
      {resource.error && <ErrorBox message={resource.error} retry={resource.refresh} />}
      {resource.data ? (
        <SettingsForm
          key={resource.data.revision + ':' + resetKey}
          initial={resource.data}
          onSaved={() => {
            setSaved(true)
            resource.refresh()
          }}
          reset={reload}
        />
      ) : (
        resource.loading && <Loading />
      )}
    </>
  )
}
