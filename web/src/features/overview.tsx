import { Tabs, TabsList, TabsTrigger, TabsContent } from '@/components/ui/tabs'
import { Choice } from '@/components/choice'
import { AccountLoads } from './account-loads'
import { useState } from 'react'
import { Activity, CircleCheck, Film, ImageIcon, ListChecks, RefreshCw, Timer } from 'lucide-react'
import { Empty, ErrorBox, Loading, More, PageIntro } from '@/components/common'
import {
  Card,
  CardHeader,
  CardTitle,
  CardContent,
  CardAction,
  CardDescription,
} from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { useResource } from '@/hooks/use-resource'
import type { JobKind, KindStats, Overview as OverviewData, Sample } from '@/lib/api'
import { number } from '@/lib/display'
import { JobsTable } from './jobs'
function successRate(completed: number, failed: number) {
  const terminal = completed + failed
  return terminal
    ? ((100 * completed) / terminal).toLocaleString('zh-CN', { maximumFractionDigits: 1 }) + '%'
    : '—'
}
function duration(totalSeconds: number, samples: number) {
  if (!samples) return '—'
  const seconds = Math.round(totalSeconds / samples)
  if (seconds < 60) return seconds + ' 秒'
  const minutes = Math.floor(seconds / 60)
  if (minutes < 60) return minutes + ' 分 ' + (seconds % 60) + ' 秒'
  return Math.floor(minutes / 60) + ' 小时 ' + (minutes % 60) + ' 分'
}

function KindBreakdown({ kind, stats }: { kind: JobKind; stats: KindStats }) {
  const image = kind === 'image'
  const Icon = image ? ImageIcon : Film
  return (
    <Card className="min-w-0 gap-4">
      <CardHeader>
        <CardTitle>
          <h2 className="flex items-center gap-2">
            <Icon className="size-4" />
            {image ? '图片任务' : '视频任务'}
          </h2>
        </CardTitle>
        <CardDescription>已提交 {number(stats.total)} 个</CardDescription>
        <CardAction>
          <More to={image ? 'jobs/images' : 'jobs/videos'}>查看任务</More>
        </CardAction>
      </CardHeader>
      <CardContent className="space-y-3">
        <dl className="grid grid-cols-4 gap-2">
          {Object.entries({
            排队中: stats.queued,
            生成中: stats.running,
            已完成: stats.completed,
            失败: stats.failed,
          }).map(([label, value]) => (
            <div key={label}>
              <dt className="text-xs text-muted-foreground">{label}</dt>
              <dd className="mt-1 font-semibold tabular-nums">{number(value)}</dd>
            </div>
          ))}
        </dl>
        <dl className="grid grid-cols-2 gap-2 border-t pt-3 text-xs">
          <div>
            <dt className="text-muted-foreground">已结束任务成功率</dt>
            <dd className="mt-1 font-medium tabular-nums">
              {successRate(stats.completed, stats.failed)}
            </dd>
          </div>
          <div>
            <dt className="text-muted-foreground">平均完成耗时</dt>
            <dd className="mt-1 font-medium tabular-nums">
              {duration(stats.elapsed_seconds, stats.timed_count)}
            </dd>
          </div>
        </dl>
      </CardContent>
    </Card>
  )
}

function fileSize(bytes: number) {
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB']
  let unit = 0
  while (bytes >= 1024 && unit < units.length - 1) {
    bytes /= 1024
    unit++
  }
  return bytes.toLocaleString('zh-CN', { maximumFractionDigits: 1 }) + ' ' + units[unit]
}

function MediaStorage({ totals }: { totals: OverviewData['media_storage'] }) {
  return (
    <Card className="min-w-0 gap-2">
      <CardHeader>
        <CardTitle>
          <h2>媒体存储</h2>
        </CardTitle>
        <CardDescription>当前存储记录，包含所选时段之前的归档。</CardDescription>
      </CardHeader>
      <CardContent>
        <Table aria-label="当前媒体存储记录">
          <TableHeader>
            <TableRow>
              <TableHead>类型</TableHead>
              {['已存文件', '文件大小', '等待', '待重试'].map((label) => (
                <TableHead key={label} className="text-end">
                  {label}
                </TableHead>
              ))}
            </TableRow>
          </TableHeader>
          <TableBody>
            {(['image', 'video'] as const).map((kind) => {
              const { files, bytes, pending, retrying } = totals[kind]
              return (
                <TableRow key={kind} className="tabular-nums">
                  <TableHead scope="row">{kind === 'image' ? '图片' : '视频'}</TableHead>
                  <TableCell className="text-end">{number(files)}</TableCell>
                  <TableCell className="text-end" title={number(bytes) + ' 字节'}>
                    {fileSize(bytes)}
                  </TableCell>
                  <TableCell className="text-end">{number(pending)}</TableCell>
                  <TableCell className="text-end">{number(retrying)}</TableCell>
                </TableRow>
              )
            })}
          </TableBody>
        </Table>
      </CardContent>
    </Card>
  )
}

const chartLabels = {
  by_kind: '按任务类型',
  total: '全部任务',
  completed: '已完成',
  failed: '失败任务',
} as const
function SampleChart({ data, range }: { data: Sample[]; range: string }) {
  const [field, setField] = useState<keyof typeof chartLabels>('by_kind'),
    [focus, setFocus] = useState<number | null>(null)
  const focused = focus === null ? undefined : data[focus]
  const fields = field === 'by_kind' ? (['image', 'video'] as const) : [field]
  const max = Math.max(4, ...fields.flatMap((key) => data.map((x) => x[key])))
  const ceiling = Math.ceil(max / 4) * 4
  const labels = (s: Sample) =>
    new Intl.DateTimeFormat(
      'zh-CN',
      range === '24h'
        ? { hour: '2-digit', minute: '2-digit', hour12: false }
        : { month: 'short', day: 'numeric' },
    ).format(s.time * 1000)
  const at = (i: number) => (data.length < 2 ? 50 : (i * 100) / (data.length - 1))
  const fieldsText = (sample: Sample) =>
    field === 'by_kind' ? '图片 ' + sample.image + ' · 视频 ' + sample.video : sample[field] + ' 个'
  const lines = fields.map((key) => ({
    key,
    label: key === 'image' ? '图片' : key === 'video' ? '视频' : chartLabels[key],
    color:
      key === 'image' ? 'var(--chart-1)' : key === 'video' ? 'var(--chart-2)' : 'var(--primary)',
    path: data
      .map((s, i) => (i === 0 ? 'M' : 'L') + at(i) * 6 + ' ' + (128 - (s[key] / ceiling) * 128))
      .join(' '),
  }))
  const xTicks = [
    ...new Set([
      0,
      Math.round((data.length - 1) * 0.25),
      Math.round((data.length - 1) * 0.5),
      Math.round((data.length - 1) * 0.75),
      data.length - 1,
    ]),
  ].filter((i) => i >= 0 && i < data.length)
  const chartName = chartLabels[field]
  return (
    <Card className="min-w-0">
      <CardHeader>
        <CardTitle>
          <h2 className="flex items-center gap-2 [&_svg]:size-4">任务趋势</h2>
        </CardTitle>
        <CardDescription>
          {range === '24h' ? '近 24 小时的任务变化' : '近 7 天的任务变化'}
        </CardDescription>
        <CardAction>
          <Choice
            label="趋势指标"
            value={field}
            onChange={(v) => {
              setField(v as typeof field)
              setFocus(null)
            }}
            options={Object.entries(chartLabels).map(([value, label]) => ({ value, label }))}
          />
        </CardAction>
      </CardHeader>
      {data.length ? (
        <>
          <div className="flex items-center gap-4 px-6 text-xs text-muted-foreground">
            {lines.map((line) => (
              <span key={line.key} className="inline-flex items-center gap-1.5">
                <i className="h-0.5 w-4" style={{ background: line.color }} />
                {line.label}
              </span>
            ))}
            <span className="ms-auto">单位：个</span>
          </div>
          <div className="flex gap-2 px-6">
            <div
              aria-hidden
              className="flex h-44 flex-col justify-between text-[10px] tabular-nums text-muted-foreground"
            >
              {[4, 3, 2, 1, 0].map((i) => (
                <span key={i}>{number((ceiling * i) / 4)}</span>
              ))}
            </div>
            <div className="min-w-0 flex-1">
              <div
                className="relative h-44 outline-offset-2 [&_svg]:block [&_svg]:h-full [&_svg]:w-full [&_svg]:overflow-visible"
                role="img"
                tabIndex={0}
                aria-label={chartName + '趋势，使用左右方向键查看各时段数量'}
                onPointerMove={(e) => {
                  const r = e.currentTarget.getBoundingClientRect()
                  setFocus(
                    Math.max(
                      0,
                      Math.min(
                        data.length - 1,
                        Math.round(((e.clientX - r.left) / r.width) * (data.length - 1)),
                      ),
                    ),
                  )
                }}
                onPointerLeave={() => setFocus(null)}
                onFocus={() => setFocus(0)}
                onBlur={() => setFocus(null)}
                onKeyDown={(e) => {
                  if (e.key === 'ArrowRight' || e.key === 'ArrowLeft') {
                    e.preventDefault()
                    setFocus((i) =>
                      Math.max(
                        0,
                        Math.min(data.length - 1, (i ?? 0) + (e.key === 'ArrowRight' ? 1 : -1)),
                      ),
                    )
                  }
                }}
              >
                <svg preserveAspectRatio="none" viewBox="0 0 600 128" aria-hidden>
                  {[0, 32, 64, 96, 128].map((y) => (
                    <line
                      key={y}
                      x1="0"
                      x2="600"
                      y1={y}
                      y2={y}
                      stroke="var(--border)"
                      strokeDasharray="3 4"
                      vectorEffect="non-scaling-stroke"
                    />
                  ))}
                  {lines.map((line) => (
                    <path
                      key={line.key}
                      d={line.path}
                      fill="none"
                      stroke={line.color}
                      strokeWidth="2.3"
                      strokeLinejoin="round"
                      vectorEffect="non-scaling-stroke"
                      strokeDasharray={
                        field === 'by_kind' && line.key === 'video' ? '5 3' : undefined
                      }
                    />
                  ))}
                </svg>
                {focused && focus !== null && (
                  <>
                    <i
                      className="pointer-events-none absolute inset-y-0 border-s border-dashed border-muted-foreground"
                      style={{ left: at(focus) + '%' }}
                    />
                    <span
                      className="pointer-events-none absolute top-2 -translate-x-1/2 whitespace-nowrap rounded bg-popover px-2 py-1 text-xs text-popover-foreground shadow"
                      style={{ left: Math.min(85, Math.max(12, at(focus))) + '%' }}
                    >
                      {labels(focused)} · {fieldsText(focused)}
                    </span>
                  </>
                )}
              </div>
              <div className="mt-2 flex justify-between gap-1 text-[10px] text-muted-foreground">
                {xTicks.map((i) => (
                  <span key={i}>{labels(data[i])}</span>
                ))}
              </div>
            </div>
          </div>
          <span className="sr-only" aria-live="polite">
            {focused ? labels(focused) + '，' + fieldsText(focused) : ''}
          </span>
        </>
      ) : (
        <Empty icon={Activity} title="暂无趋势数据" />
      )}
    </Card>
  )
}
export function Overview() {
  const [range, setRange] = useState('24h')
  const [refreshToken, setRefreshToken] = useState(0)
  const resource = useResource<OverviewData>('/overview?range=' + range, 30000)
  const data = resource.data
  const totals = data?.metrics
  const kinds = data?.by_kind
  const metrics = totals &&
    kinds && [
      {
        name: '任务总量',
        icon: ListChecks,
        value: number(totals.total),
        sub: '所选时段提交的任务',
      },
      {
        name: '成功率',
        icon: CircleCheck,
        value: successRate(totals.completed, totals.failed),
        sub:
          '已结束 ' +
          number(totals.completed + totals.failed) +
          ' 个，其中失败 ' +
          number(totals.failed) +
          ' 个',
      },
      {
        name: '平均完成耗时',
        icon: Timer,
        value: duration(
          kinds.image.elapsed_seconds + kinds.video.elapsed_seconds,
          kinds.image.timed_count + kinds.video.timed_count,
        ),
        sub: '从任务提交到成功完成',
      },
      {
        name: '当前在途 / 全局上限',
        icon: Activity,
        value: number(totals.active) + ' / ' + number(data.settings.max_active_total),
        sub: '所有时段排队和生成中的任务',
      },
    ]
  return (
    <Tabs value={range} onValueChange={setRange} className="gap-4">
      <PageIntro title="运行概览" description="查看图片和视频任务的生成情况与账号负载。">
        <TabsList aria-label="统计范围">
          <TabsTrigger value="24h">近 24 小时</TabsTrigger>
          <TabsTrigger value="7d">近 7 天</TabsTrigger>
        </TabsList>
        <Button
          variant="outline"
          size="icon"
          onClick={() => {
            resource.refresh()
            setRefreshToken((v) => v + 1)
          }}
          title="刷新概览"
          aria-label="刷新概览"
        >
          <RefreshCw size={15} className={resource.loading ? 'animate-spin' : ''} />
        </Button>
      </PageIntro>
      <TabsContent value={range} className="space-y-4">
        {resource.error && <ErrorBox message={resource.error} retry={resource.refresh} />}
        {!data ? (
          resource.loading && <Loading />
        ) : (
          <>
            <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 xl:grid-cols-4">
              {metrics?.map(({ name, icon: Icon, sub, value }) => (
                <Card key={name} className="gap-2">
                  <CardHeader className="flex items-center justify-between gap-2">
                    <CardTitle className="text-sm font-medium">{name}</CardTitle>
                    <Icon className="size-4 text-muted-foreground" />
                  </CardHeader>
                  <CardContent>
                    <p className="text-2xl font-bold tabular-nums">{value}</p>
                    <p className="text-xs text-muted-foreground">{sub}</p>
                  </CardContent>
                </Card>
              ))}
            </div>
            <div className="grid gap-4 lg:grid-cols-2">
              <KindBreakdown kind="image" stats={data.by_kind.image} />
              <KindBreakdown kind="video" stats={data.by_kind.video} />
            </div>
            <div className="grid grid-cols-1 gap-4 lg:grid-cols-7 lg:[&>div:first-child]:col-span-4 lg:[&>div:last-child]:col-span-3">
              <SampleChart data={data.series || []} range={range} />
              <AccountLoads refreshToken={refreshToken} />
            </div>
            <MediaStorage totals={data.media_storage} />
            <Card className="min-w-0">
              <CardHeader>
                <CardTitle>
                  <h2 className="flex items-center gap-2 [&_svg]:size-4">最近任务</h2>
                </CardTitle>
                <CardDescription>最近提交的图片和视频任务</CardDescription>
              </CardHeader>
              <JobsTable items={data.recent || []} />
            </Card>
            {resource.time && (
              <p className="text-end text-xs text-muted-foreground">
                <i />
                上次更新 {resource.time.toLocaleTimeString('zh-CN', { hour12: false })} · 每 30
                秒刷新
              </p>
            )}
          </>
        )}
      </TabsContent>
    </Tabs>
  )
}
