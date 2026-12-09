import { useRef, useState, type FormEvent } from 'react'
import { LoaderCircle } from 'lucide-react'
import { ErrorBox } from '@/components/common'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { accountPath, errorMessage, request } from '@/lib/api'

export function AuthorizationCallback({
  accountID,
  disabled,
  onBusyChange,
  onRefresh,
}: {
  accountID: string
  disabled: boolean
  onBusyChange: (busy: boolean) => void
  onRefresh: () => void
}) {
  // The callback contains a one-time code. Keep it only in this form's memory.
  const [url, setURL] = useState('')
  const [submitting, setSubmitting] = useState(false)
  const [accepted, setAccepted] = useState(false)
  const [error, setError] = useState('')
  const pending = useRef(false)

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (disabled || pending.current || accepted || !url.trim()) return
    pending.current = true
    setSubmitting(true)
    onBusyChange(true)
    setError('')
    try {
      await request(accountPath(accountID) + '/login/callback', 'POST', { url: url.trim() })
      setURL('')
      setAccepted(true)
    } catch (err) {
      setError(errorMessage(err))
    } finally {
      pending.current = false
      setSubmitting(false)
      onBusyChange(false)
      // A response can be lost after the server has completed authorization.
      onRefresh()
    }
  }

  return (
    <form onSubmit={submit} className="space-y-3 rounded-md border p-3">
      <div className="space-y-1">
        <Label htmlFor="authorization-callback-url">授权后的完整回调地址</Label>
        <p id="authorization-callback-help" className="text-xs leading-relaxed text-muted-foreground">
          远程管理台仍在等待授权时，请复制授权后页面地址栏中的完整链接，粘贴到这里完成授权，无需 SSH 隧道。该回调页无法访问或提示授权无效时，也可使用此方式。
          请保留链接中的全部参数，不要改成服务器地址。已自动完成授权时无需填写。
        </p>
      </div>
      <Input
        id="authorization-callback-url"
        type="text"
        inputMode="url"
        autoComplete="off"
        spellCheck={false}
        maxLength={16384}
        value={url}
        onChange={(event) => { setURL(event.target.value); setError('') }}
        placeholder="http://127.0.0.1:8766/callback?code=…&state=…"
        aria-describedby="authorization-callback-help"
        aria-invalid={!!error}
        disabled={disabled || submitting || accepted}
        className="font-mono"
      />
      {error && <ErrorBox message={error} />}
      {accepted && <p role="status" className="text-sm text-muted-foreground">已提交，正在更新授权状态…</p>}
      <Button type="submit" disabled={disabled || submitting || accepted || !url.trim()}>
        {submitting && <LoaderCircle className="size-4 animate-spin" />}
        {submitting ? '正在确认授权…' : '提交回调地址'}
      </Button>
    </form>
  )
}
