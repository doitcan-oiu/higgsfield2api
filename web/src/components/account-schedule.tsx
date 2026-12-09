import { Badge } from '@/components/common'
import type { Account } from '@/lib/api'
import { accountLabels, dateTime } from '@/lib/display'

export function AccountSchedule({ account }: { account: Account }) {
  const now = Date.now() / 1000
  const delays = [
    { kind: 'maintenance', name: '授权维护', until: account.maintenance_until || 0 },
    { kind: 'cooldown', name: '限流冷却', until: account.cooldown_until || 0 },
  ].filter((delay) => delay.until > now)
  const status = account.status || (account.enabled ? 'ready' : 'login_required')
  return (
    <div className="space-y-1 [&>div]:flex [&>div]:flex-wrap [&>div]:items-center [&>div]:gap-2 [&_time]:text-xs [&_time]:text-muted-foreground">
      <Badge value={status}>{accountLabels[status]}</Badge>
      {delays.map(({ kind, name, until }) => (
        <div key={kind}>
          <Badge value={kind}>{name}</Badge>
          <time dateTime={new Date(until * 1000).toISOString()} title={dateTime(until)}>
            至 {dateTime(until, true)}
          </time>
        </div>
      ))}
    </div>
  )
}
