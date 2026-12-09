import {
  AlertCircle,
  ArrowUpRight,
  Check,
  ChevronLeft,
  ChevronRight,
  Inbox,
  LoaderCircle,
  type LucideIcon,
} from 'lucide-react'
import { Link } from '@tanstack/react-router'
import type { ReactNode } from 'react'
import { Alert, AlertDescription } from './ui/alert'
import { Badge as StatusBadge } from './ui/badge'
import { Button } from './ui/button'

export function PageIntro({
  title,
  description,
  children,
}: {
  title: string
  description: string
  children?: ReactNode
}) {
  return (
    <div className="flex flex-wrap items-center justify-between gap-3">
      <div>
        <h1 className="text-2xl font-bold tracking-tight">{title}</h1>
        <p className="mt-1 text-sm text-muted-foreground">{description}</p>
      </div>
      {children && <div className="flex flex-wrap items-center gap-2">{children}</div>}
    </div>
  )
}
export function Empty({
  title,
  description,
  icon: Icon = Inbox,
  action,
}: {
  title: string
  description?: string
  icon?: LucideIcon
  action?: ReactNode
}) {
  return (
    <div className="flex min-h-32 flex-col items-center justify-center gap-2 px-4 py-6 text-center">
      <Icon aria-hidden className="size-5 text-muted-foreground" />
      <p className="text-sm font-medium">{title}</p>
      {description && <p className="max-w-sm text-xs text-muted-foreground">{description}</p>}
      {action}
    </div>
  )
}
export function ErrorBox({ message, retry }: { message: string; retry?: () => void }) {
  return (
    <Alert variant="destructive">
      <AlertCircle />
      <AlertDescription>
        <span>{message}</span>
        {retry && (
          <Button variant="link" size="sm" className="h-auto p-0" onClick={retry}>
            重试
          </Button>
        )}
      </AlertDescription>
    </Alert>
  )
}
export function Loading() {
  return (
    <p
      role="status"
      className="flex items-center justify-center gap-2 p-6 text-sm text-muted-foreground"
    >
      <LoaderCircle aria-hidden className="size-4 animate-spin" />
      正在读取…
    </p>
  )
}
export function Success({ children }: { children: ReactNode }) {
  return (
    <Alert role="status">
      <Check />
      <AlertDescription>{children}</AlertDescription>
    </Alert>
  )
}
export function Badge({ value, children }: { value: string; children: ReactNode }) {
  const variant = ['error', 'failed', 'unavailable'].includes(value)
    ? 'destructive'
    : ['ready', 'enabled', 'completed'].includes(value)
      ? 'default'
      : ['paused', 'queued', 'login_required'].includes(value)
        ? 'outline'
        : 'secondary'
  return <StatusBadge variant={variant}>{children}</StatusBadge>
}
export function More({ to, children = '查看全部' }: { to: string; children?: ReactNode }) {
  return (
    <Button asChild variant="link" size="sm" className="h-auto p-0">
      <Link to={'/' + to}>
        {children}
        <ArrowUpRight />
      </Link>
    </Button>
  )
}
export function Pager({
  page,
  total,
  limit,
  onPage,
}: {
  page: number
  total: number
  limit: number
  onPage: (n: number) => void
}) {
  const max = Math.max(1, Math.ceil(total / limit))
  return (
    <div className="flex items-center justify-between gap-2 px-6 text-sm">
      <span className="text-muted-foreground">共 {total} 条记录</span>
      <div className="flex items-center gap-2">
        <Button
          size="icon"
          variant="outline"
          onClick={() => onPage(page - 1)}
          disabled={page <= 1}
          aria-label="上一页"
        >
          <ChevronLeft />
        </Button>
        <span className="tabular-nums">
          {page} / {max}
        </span>
        <Button
          size="icon"
          variant="outline"
          onClick={() => onPage(page + 1)}
          disabled={page >= max}
          aria-label="下一页"
        >
          <ChevronRight />
        </Button>
      </div>
    </div>
  )
}
