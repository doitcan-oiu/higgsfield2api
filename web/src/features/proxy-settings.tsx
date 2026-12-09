import { useId, useState, type FormEvent } from 'react'
import { Choice } from '@/components/choice'
import { ErrorBox, Loading, Success } from '@/components/common'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { useResource } from '@/hooks/use-resource'
import {
  ApiError,
  errorMessage,
  request,
  type ProxyChoice,
  type ProxyConfig,
  type ProxyConnection,
  type ProxyMode,
  type ProxyProtocol,
} from '@/lib/api'

const globalModes = [
  { value: 'direct', label: '直连' },
  { value: 'private', label: '使用代理' },
]
const accountModes = [
  { value: 'global', label: '跟随全局' },
  { value: 'private', label: '私有代理' },
  { value: 'direct', label: '直连' },
]
const defaultPorts: Record<ProxyProtocol, string> = {
  http: '80',
  https: '443',
  socks5: '1080',
  socks5h: '1080',
}
const protocols = Object.keys(defaultPorts).map((value) => ({ value, label: value.toUpperCase() }))

interface ProxyFormProps {
  global?: boolean
  initial?: ProxyConfig
  busy?: boolean
  onSave: (choice: ProxyChoice) => Promise<void>
  reload?: () => void
}

// A new account uses this same form before it has an ID or a persisted config.
export function ProxyForm({ global = false, initial, busy, onSave, reload }: ProxyFormProps) {
  const id = useId()
  const modes = global ? globalModes : accountModes
  const [mode, setMode] = useState<ProxyMode>(initial?.mode ?? (global ? 'direct' : 'global'))
  const [connection, setConnection] = useState<ProxyConnection>(
    initial?.connection ?? { protocol: 'http', host: '', port: '' },
  )
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [clearCredentials, setClearCredentials] = useState(false)
  const [saving, setSaving] = useState(false)
  const [error, setError] = useState('')
  const [conflict, setConflict] = useState(false)

  const sameEndpoint =
    initial?.connection?.protocol === connection.protocol &&
    initial.connection.host === connection.host.trim() &&
    initial.connection.port === connection.port
  const savedAuth = initial?.has_credentials && sameEndpoint
  const editingAuth = username !== '' || password !== ''
  const replacing = !sameEndpoint || editingAuth || clearCredentials
  const dirty = !initial || mode !== initial.mode || (mode === 'private' && replacing)
  const disabled = saving || busy
  const authPlaceholder = savedAuth && !editingAuth && !clearCredentials ? '已保存' : '可留空'

  async function submit(event: FormEvent) {
    event.preventDefault()
    if (!dirty || disabled || (conflict && reload)) return
    const choice: ProxyChoice = { mode }
    if (mode === 'private' && replacing) {
      const host = connection.host.trim()
      if (!host) {
        setError('请输入代理地址。')
        return
      }
      if (connection.port && (Number(connection.port) < 1 || Number(connection.port) > 65535)) {
        setError('端口应为 1 至 65535 之间的整数。')
        return
      }
      choice.connection = { ...connection, host, username, password }
    }
    setSaving(true)
    setError('')
    setConflict(false)
    try {
      await onSave(choice)
    } catch (err) {
      setError(errorMessage(err))
      setConflict(err instanceof ApiError && err.status === 409)
    } finally {
      setSaving(false)
    }
  }

  return (
    <form className="space-y-4" onSubmit={submit}>
      <Tabs
        value={mode}
        className="gap-3"
        onValueChange={(value) => {
          setMode(value as ProxyMode)
          setError('')
        }}
      >
        <span className="text-sm font-medium" id={id + '-mode'}>
          代理模式
        </span>
        <TabsList aria-labelledby={id + '-mode'}>
          {modes.map((item) => (
            <TabsTrigger key={item.value} value={item.value} disabled={disabled}>
              {item.label}
            </TabsTrigger>
          ))}
        </TabsList>
        <TabsContent value="private" className="space-y-3">
          <fieldset disabled={disabled} className="grid min-w-0 gap-4 sm:grid-cols-2">
            <div className="space-y-2 sm:col-span-2">
              <Label htmlFor={id + '-protocol'}>协议</Label>
              <Choice
                id={id + '-protocol'}
                label="协议"
                options={protocols}
                value={connection.protocol}
                disabled={disabled}
                onChange={(value) =>
                  setConnection({ ...connection, protocol: value as ProxyProtocol })
                }
              />
            </div>
            <div className="min-w-0 space-y-2">
              <Label htmlFor={id + '-host'}>地址</Label>
              <Input
                id={id + '-host'}
                required
                value={connection.host}
                autoCapitalize="none"
                spellCheck={false}
                autoComplete="off"
                placeholder="域名或 IP"
                onChange={(e) => setConnection({ ...connection, host: e.target.value })}
              />
            </div>
            <div className="min-w-0 space-y-2">
              <Label htmlFor={id + '-port'}>端口</Label>
              <Input
                id={id + '-port'}
                inputMode="numeric"
                pattern="[0-9]{1,5}"
                title="1 至 65535"
                maxLength={5}
                autoComplete="off"
                value={connection.port}
                placeholder={'默认 ' + defaultPorts[connection.protocol]}
                onChange={(e) => setConnection({ ...connection, port: e.target.value })}
              />
            </div>
            <div className="min-w-0 space-y-2">
              <Label htmlFor={id + '-username'}>账号</Label>
              <Input
                id={id + '-username'}
                type="text"
                value={username}
                autoComplete="off"
                autoCapitalize="none"
                spellCheck={false}
                placeholder={authPlaceholder}
                onChange={(e) => setUsername(e.target.value)}
              />
            </div>
            <div className="min-w-0 space-y-2">
              <Label htmlFor={id + '-password'}>密码</Label>
              <Input
                id={id + '-password'}
                type="password"
                value={password}
                autoComplete="new-password"
                placeholder={authPlaceholder}
                onChange={(e) => setPassword(e.target.value)}
              />
            </div>
          </fieldset>
          {savedAuth && (
            <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted-foreground">
              <span>
                {editingAuth
                  ? '保存时会用输入的账号和密码替换原认证。'
                  : clearCredentials
                    ? '保存后将使用无认证连接。'
                    : '已保存认证。填写新账号或密码可替换原认证。'}
              </span>
              {!editingAuth && (
                <Button
                  type="button"
                  variant="link"
                  size="sm"
                  className="h-auto px-0 text-xs"
                  disabled={disabled}
                  onClick={() => setClearCredentials(!clearCredentials)}
                >
                  {clearCredentials ? '保留原认证' : '清除已保存的认证'}
                </Button>
              )}
            </div>
          )}
          {initial?.has_credentials && !sameEndpoint && (
            <p className="text-xs text-muted-foreground">
              新代理需要认证时，请填写对应的账号和密码。
            </p>
          )}
        </TabsContent>
        {modes
          .filter((item) => item.value !== 'private')
          .map((item) => (
            <TabsContent key={item.value} value={item.value} className="empty:hidden">
              {initial?.configured && (
                <p className="text-sm text-muted-foreground">
                  保存后会清除此处的代理地址和认证信息。
                </p>
              )}
            </TabsContent>
          ))}
      </Tabs>
      {error && <ErrorBox message={error} />}
      <div className="flex flex-wrap gap-2">
        {conflict && reload && (
          <Button type="button" variant="outline" onClick={reload}>
            加载最新配置
          </Button>
        )}
        <Button type="submit" disabled={disabled || !dirty || (conflict && !!reload)}>
          {disabled
            ? initial
              ? '正在保存…'
              : '正在获取链接…'
            : initial
              ? '保存代理设置'
              : '获取登录链接'}
        </Button>
      </div>
    </form>
  )
}

export function ProxySettings({ path, global }: { path: string; global?: boolean }) {
  const resource = useResource<ProxyConfig>(path)
  const [saved, setSaved] = useState<{ path: string; config: ProxyConfig } | null>(null)
  const latestSave = saved?.path === path ? saved.config : undefined
  const current =
    latestSave && (!resource.data || latestSave.revision >= resource.data.revision)
      ? latestSave
      : resource.data

  return (
    <div className="space-y-4">
      {resource.error && <ErrorBox message={resource.error} retry={resource.refresh} />}
      {latestSave && current === latestSave && (
        <Success>代理设置已保存，后续 MCP 请求将使用此设置。</Success>
      )}
      {current ? (
        <ProxyForm
          key={path + ':' + current.revision}
          initial={current}
          global={global}
          reload={resource.refresh}
          onSave={async (choice) => {
            const config = await request<ProxyConfig>(path, 'PUT', {
              ...choice,
              revision: current.revision,
            })
            setSaved({ path, config })
          }}
        />
      ) : (
        resource.loading && <Loading />
      )}
    </div>
  )
}
