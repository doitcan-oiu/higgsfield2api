import { useRef, useState, type FormEvent } from 'react'
import { LoaderCircle } from 'lucide-react'
import { ErrorBox } from '@/components/common'
import { PasswordInput } from '@/components/password-input'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { Label } from '@/components/ui/label'
import { AuthLayout } from '@/features/auth/auth-layout'
import { errorMessage, request } from '@/lib/api'

export function SignIn({
  onSuccess,
  expired = false,
}: {
  onSuccess: () => void
  expired?: boolean
}) {
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const keyRef = useRef<HTMLInputElement>(null)
  async function submit(e: FormEvent) {
    e.preventDefault()
    const key = keyRef.current?.value.trim()
    if (!key || busy) return
    setBusy(true)
    setError('')
    try {
      await request('/session', 'POST', { key })
      onSuccess()
    } catch (err) {
      setError(errorMessage(err))
      keyRef.current?.focus()
    } finally {
      setBusy(false)
    }
  }
  return (
    <AuthLayout>
      <Card className="w-full sm:w-sm">
        <CardHeader>
          <CardTitle className="text-lg tracking-tight">Higgsfield 管理员登录</CardTitle>
          <CardDescription>输入网关管理密钥，进入控制台。</CardDescription>
        </CardHeader>
        <CardContent className="space-y-4">
          {expired && !error && (
            <p role="status" className="text-sm">
              会话已过期，请重新登录。
            </p>
          )}
          {error && <ErrorBox message={error} />}
          <form onSubmit={submit} className="grid gap-4">
            <div className="grid gap-2">
              <Label htmlFor="adminKey">管理密钥</Label>
              <PasswordInput
                id="adminKey"
                ref={keyRef}
                required
                autoComplete="current-password"
                placeholder="输入管理密钥"
                autoCapitalize="off"
                autoCorrect="off"
                spellCheck={false}
              />
            </div>
            <Button type="submit" disabled={busy}>
              {busy && <LoaderCircle className="animate-spin" />}
              {busy ? '正在验证' : '登录控制台'}
            </Button>
          </form>
          <p className="text-xs leading-relaxed text-muted-foreground">
            首次登录请使用部署目录 .env 中的 H2_ADMIN_KEY。
          </p>
        </CardContent>
      </Card>
    </AuthLayout>
  )
}
