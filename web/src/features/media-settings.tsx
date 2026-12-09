import { useState, type FormEvent } from 'react'
import { HardDrive, Save } from 'lucide-react'
import { Choice } from '@/components/choice'
import { ErrorBox, Loading, Success } from '@/components/common'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Switch } from '@/components/ui/switch'
import { useResource } from '@/hooks/use-resource'
import { ApiError, errorMessage, request } from '@/lib/api'

type Backend = 'local' | 's3'

interface MediaConfig {
  revision: number
  proxy_images: boolean
  proxy_videos: boolean
  public_base_url: string
  backend: Backend
  s3: {
    endpoint: string
    region: string
    bucket: string
    path_style: boolean
    public_object_url: string
    credentials_configured: boolean
  }
}

const mediaPath = '/settings/media'
const storageChoices = [
  { value: 'local', label: '本地存储' },
  { value: 's3', label: 'S3 兼容对象存储' },
]

function MediaForm({ initial, onSaved, reload }: {
  initial: MediaConfig
  onSaved: (next: MediaConfig) => void
  reload: () => void
}) {
  const [images, setImages] = useState(initial.proxy_images)
  const [videos, setVideos] = useState(initial.proxy_videos)
  const [backend, setBackend] = useState<Backend>(initial.backend)
  const [publicURL, setPublicURL] = useState(initial.public_base_url)
  const [s3, setS3] = useState(initial.s3)
  const [objectURL, setObjectURL] = useState<string>()
  const [accessKey, setAccessKey] = useState('')
  const [secretKey, setSecretKey] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [conflict, setConflict] = useState(false)

  const credentialsRequired = !initial.s3.credentials_configured ||
    s3.endpoint.trim().replace(/\/$/, '').toLowerCase() !== initial.s3.endpoint.toLowerCase()
  const destinationChanged = s3.endpoint !== initial.s3.endpoint || s3.region !== initial.s3.region ||
    s3.bucket !== initial.s3.bucket || s3.path_style !== initial.s3.path_style
  const savedObjectURL = destinationChanged ? '' : initial.s3.public_object_url
  const dirty = images !== initial.proxy_images || videos !== initial.proxy_videos ||
    publicURL !== initial.public_base_url || backend !== initial.backend ||
    (backend === 's3' && (destinationChanged || (objectURL !== undefined && objectURL !== savedObjectURL) || !!accessKey || !!secretKey))

  function changeDestination(change: Partial<MediaConfig['s3']>) {
    setS3({ ...s3, ...change })
    setObjectURL(undefined)
  }

  async function save(event: FormEvent) {
    event.preventDefault()
    if (busy || !dirty) return
    setBusy(true)
    setError('')
    try {
      const config = await request<MediaConfig>(mediaPath, 'PUT', {
        revision: initial.revision,
        proxy_images: images,
        proxy_videos: videos,
        public_base_url: publicURL.trim(),
        backend,
        ...(backend === 's3' ? { s3: {
          endpoint: s3.endpoint.trim(),
          bucket: s3.bucket.trim(),
          region: s3.region.trim(),
          path_style: s3.path_style,
          public_object_url: objectURL?.trim(),
          access_key: accessKey,
          secret_key: secretKey,
        } } : {}),
      })
      onSaved(config)
    } catch (cause) {
      setError(errorMessage(cause))
      setConflict(cause instanceof ApiError && cause.status === 409)
    } finally {
      setBusy(false)
    }
  }

  return (
    <form onSubmit={save} className="space-y-5">
      <fieldset disabled={busy} className="grid min-w-0 gap-5">
        <div className="grid gap-3 sm:grid-cols-2">
          <div className="flex items-center justify-between gap-4 rounded-md border p-3">
            <Label htmlFor="proxy-images">代理图片</Label>
            <Switch id="proxy-images" checked={images} onCheckedChange={setImages} />
          </div>
          <div className="flex items-center justify-between gap-4 rounded-md border p-3">
            <Label htmlFor="proxy-videos">代理视频</Label>
            <Switch id="proxy-videos" checked={videos} onCheckedChange={setVideos} />
          </div>
        </div>
        <div className="space-y-2">
          <Label htmlFor="media-backend">存储位置</Label>
          <Choice id="media-backend" label="存储位置" options={storageChoices} value={backend}
            onChange={(value) => setBackend(value as Backend)} disabled={busy} />
          {backend === 'local' && <p className="text-xs text-muted-foreground">
            文件保存在网关的持久化数据卷 <code>/data/media</code>。
          </p>}
        </div>
        {backend === 's3' && (
          <div className="grid min-w-0 gap-4 rounded-md border p-4 sm:grid-cols-2">
            <div className="space-y-2 sm:col-span-2">
              <Label htmlFor="media-endpoint">S3 Endpoint</Label>
              <Input id="media-endpoint" type="url" required autoCapitalize="none" spellCheck={false}
                value={s3.endpoint} onChange={(e) => changeDestination({ endpoint: e.target.value })}
                placeholder="https://s3.us-east-1.amazonaws.com" />
              <p className="text-xs text-muted-foreground">填写服务端点和独立的 Bucket 名称。支持 AWS S3、Cloudflare R2、阿里云 OSS 和 MinIO 等兼容服务。</p>
            </div>
            <div className="space-y-2">
              <Label htmlFor="media-bucket">Bucket</Label>
              <Input id="media-bucket" required autoCapitalize="none" spellCheck={false} value={s3.bucket}
                onChange={(e) => changeDestination({ bucket: e.target.value })} />
            </div>
            <div className="space-y-2">
              <Label htmlFor="media-region">签名区域（Region）</Label>
              <Input id="media-region" required placeholder="us-east-1" autoCapitalize="none" spellCheck={false} value={s3.region}
                onChange={(e) => changeDestination({ region: e.target.value })} />
              <p className="text-xs text-muted-foreground">使用服务商提供的 Region。R2 可填 auto。</p>
            </div>
            <div className="space-y-2">
              <Label htmlFor="media-access-key">Access Key ID</Label>
              <Input id="media-access-key" type="password" required={credentialsRequired}
                autoComplete="new-password" spellCheck={false} autoCapitalize="none" value={accessKey}
                placeholder={credentialsRequired ? '' : '已保存，留空沿用'}
                onChange={(e) => setAccessKey(e.target.value)} />
            </div>
            <div className="space-y-2">
              <Label htmlFor="media-secret-key">Secret Access Key</Label>
              <Input id="media-secret-key" type="password" required={credentialsRequired}
                autoComplete="new-password" spellCheck={false} autoCapitalize="none" value={secretKey}
                placeholder={credentialsRequired ? '' : '已保存，留空沿用'}
                onChange={(e) => setSecretKey(e.target.value)} />
            </div>
            <div className="flex items-center justify-between gap-4 sm:col-span-2">
              <div className="space-y-1">
                <Label htmlFor="media-path-style">路径式寻址（Path Style）</Label>
                <p className="text-xs text-muted-foreground">MinIO 等服务可开启。阿里云 OSS 使用默认的虚拟主机寻址。</p>
              </div>
              <Switch id="media-path-style" checked={s3.path_style} onCheckedChange={(v) => changeDestination({ path_style: v })} />
            </div>
            <div className="space-y-2 sm:col-span-2">
              <Label htmlFor="media-object-url">对象存储公网地址</Label>
              <Input id="media-object-url" type="url" autoCapitalize="none" spellCheck={false}
                value={objectURL ?? savedObjectURL} onChange={(e) => setObjectURL(e.target.value)}
                placeholder={destinationChanged ? '留空沿用此目的地已保存的设置' : 'https://pub-example.r2.dev'} />
              <p className="text-xs text-muted-foreground">填写已开放读取的 Bucket HTTPS 根地址，可用 R2 的 r2.dev 地址或自定义域名。持有直链即可读取，无固定到期时间。未配置公网地址时使用网关签名链接。</p>
            </div>
          </div>
        )}
        <div className="space-y-2">
          <Label htmlFor="media-public-url">网关分享地址</Label>
          <Input id="media-public-url" type="url" placeholder="https://media.example.com" autoCapitalize="none"
            spellCheck={false} value={publicURL} onChange={(e) => setPublicURL(e.target.value)} />
          <p className="text-xs text-muted-foreground">使用网关签名链接时的访问地址。留空时使用本次请求的地址。</p>
        </div>
      </fieldset>
      {error && <ErrorBox message={error} />}
      <div className="flex flex-wrap gap-2">
        {conflict && <Button type="button" variant="outline" onClick={reload}>加载最新配置</Button>}
        <Button type="submit" disabled={!dirty || busy || conflict}><Save />{busy ? '保存中…' : '保存媒体设置'}</Button>
      </div>
    </form>
  )
}

export function MediaSettings() {
  const resource = useResource<MediaConfig>(mediaPath)
  const [saved, setSaved] = useState<MediaConfig | null>(null)
  const current = saved && (!resource.data || saved.revision >= resource.data.revision) ? saved : resource.data
  return (
    <Card className="min-w-0">
      <CardHeader>
        <CardTitle><h2 className="flex items-center gap-2"><HardDrive className="size-4" />媒体代理与存储</h2></CardTitle>
        <CardDescription>开启后，新完成的对应任务会保存一份媒体文件用于分享。</CardDescription>
      </CardHeader>
      <CardContent className="space-y-4">
        {saved && current === saved && <Success>媒体代理设置已保存。</Success>}
        {resource.error && <ErrorBox message={resource.error} retry={resource.refresh} />}
        {current ? <MediaForm key={current.revision} initial={current} onSaved={setSaved} reload={resource.refresh} />
          : resource.loading && <Loading />}
      </CardContent>
    </Card>
  )
}
