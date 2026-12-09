# Higgsfield2API

提供 OpenAI 风格的图片和视频接口，通过 Higgsfield 账号生成内容。

## 启动说明

安装 Docker 和 Docker Compose，在项目目录执行：

```sh
./scripts/init-env.sh
docker compose up -d --build
docker compose ps
curl -fsS http://127.0.0.1:8080/healthz
```

API 和管理台监听 `0.0.0.0:8080`，可通过 `http://服务器IP:8080` 访问。本机可使用 [管理台](http://127.0.0.1:8080/admin/)。

首次启动后：

1. 使用 `.env` 中的 `H2_ADMIN_KEY` 登录 `/admin/`。
2. 点击「账号管理 → 添加账号」，打开授权链接，登录 Higgsfield 并同意授权。
3. 如有多个工作区，在账号详情选择一个，等待账号就绪。
4. 调用接口时使用 `.env` 中的 `H2_API_KEY_POOL` 作为 API Key。`H2_POOL_TOKEN` 供容器内部使用，无需填入客户端。

**远程服务器授权**：在管理台打开官方授权链接，登录并同意授权后，浏览器会跳转到 `http://127.0.0.1:8766/callback?...`（旧客户端可能是 `localhost`）。如果远程管理台仍在等待授权，复制回调页面地址栏中的完整链接，返回账号授权面板，粘贴到「授权后的完整回调地址」，点击「提交回调地址」。即使回调页无法访问或提示授权无效，也可使用此方式。等待账号就绪即可，无需 SSH 隧道。

这里填写的是授权完成后的完整链接，包含 `code` 和 `state` 等参数，不是服务器域名或 IP。上游客户端限制了回调地址，不能直接把 `127.0.0.1` 换成服务器地址。回调链接仅用于当前这次授权；超过 10 分钟未完成时重新获取授权链接。

本机部署仍可自动接收回调，`8766` 端口保持本机监听。远程部署也可选择 SSH 隧道自动接收，在打开授权链接的电脑上执行并保持连接直到授权完成：

```sh
ssh -N -L 8766:127.0.0.1:8766 user@服务器IP
```

更新与停止：

```sh
docker compose up -d --build  # 更新并启动
docker compose logs -f gateway  # 查看日志
docker compose down  # 停止，保留账号和任务数据
```

账号和任务保存在 Docker 命名卷中；`docker compose down -v` 会删除这些数据。

## 调用说明

客户端 Base URL 为 `http://服务器IP:8080/v1`，API Key 为 `H2_API_KEY_POOL`。下面的命令在项目目录执行，需要 `curl`、`jq` 和 `openssl`：

```sh
. ./.env
base=http://127.0.0.1:8080  # 远程调用时替换为服务器地址
key="$H2_API_KEY_POOL"
```

请求通过 `Authorization: Bearer <API Key>` 认证。试用账号向上游提交时始终使用 `use_unlim: true`。混合账号池在上游明确拒绝免费请求后，默认可以换另一个有付费订阅的账号。要确保整条请求只用 Unlimited，添加 `X-Higgsfield-Billing-Mode: unlimited`，上游拒绝时请求结束。

每次新生成使用新的 `Idempotency-Key`。超时后重试同一请求时复用原值；更换参数或计费模式时使用新值。

| 方法与路径 | 用途 |
|---|---|
| `GET /v1/models` | 查询模型列表 |
| `POST /v1/videos` | 创建视频任务，返回任务 ID |
| `GET /v1/videos/{id}` | 查询视频状态和进度 |
| `GET /v1/videos/{id}/content` | 下载已完成的视频 |
| `POST /v1/images/generations` | 文生图，同步返回结果 |
| `POST /v1/images/edits` | 按模型角色上传参考素材进行编辑，同步返回结果 |
| `GET /balance` | 查询账号余额与工作区信息 |

### 查询模型

```sh
curl -fsS "$base/v1/models" -H "Authorization: Bearer $key" | jq
```

目录按当前项目的账号汇总图片和视频模型。上游提供的 `parameters`、`medias`、`aspect_ratios` 和 `supports_unlim` 可以直接用于构建请求。老版本 worker 缺少目录能力或账号池为空时，`catalog_source: "legacy"` 表示使用兼容清单。

要核对单个试用账号，在管理台打开「账号管理 → 账号详情」。图片和视频清单按当前工作区向 Higgsfield 分页查询，显示上游模型名称。上游支持 Unlimited 的音频模型在详情中单列。网关目前提供图片和视频生成接口，具体可用的分辨率、时长和剩余权益以 Higgsfield 对该账号的确认为准。

```sh
curl -fsS "$base/v1/models" -H "Authorization: Bearer $key" \
  | jq '.data[] | select(.id == "seedance_2_5") | {id,parameters,medias,aspect_ratios,supports_unlim}'
```

### 生成视频

以 Seedance 2.5、720p、4 秒、仅 Unlimited 为例：

```sh
request_id=$(openssl rand -hex 16)
job=$(curl --fail-with-body -sS "$base/v1/videos" \
  -H "Authorization: Bearer $key" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: $request_id" \
  -H "X-Higgsfield-Billing-Mode: unlimited" \
  -d '{"model":"seedance_2_5","prompt":"晨光下，一只白鹭从湖面起飞","size":"1280x720","seconds":4}')
printf '%s\n' "$job" | jq
id=$(printf '%s' "$job" | jq -er .id)
```

每隔约 8 秒查询一次，直到 `status` 为 `completed` 或 `failed`；失败原因见 `error`：

```sh
curl -fsS "$base/v1/videos/$id" -H "Authorization: Bearer $key" | jq
```

启用媒体存储时，完成的任务会在 `url` 中返回下载地址。配置对象存储公网地址后，客户端直接 GET 该 URL 即可从桶下载，无需附带网关密钥。也可以通过网关的内容接口下载：

```sh
curl --fail -sS "$base/v1/videos/$id/content" \
  -H "Authorization: Bearer $key" -o "$id.mp4"
```

图片和视频均可用目录里的模型 ID 以及原生参数。JSON 支持顶层字段和 `params` 对象，表单支持 `-F 'params={...}'`。同一参数只传一次。原有 `model`、`prompt`、`seconds`、`size` 和单张 `input_reference` 调用继续可用。省略模型的普通视频请求默认使用 Seedance 2.5、720p、4 秒。

Seedance 2.5 支持首尾帧、参考图、参考视频、参考音频、视频编辑和延长。下面用一张图片、一段视频及一段音频生成视频，明确指定只用 Unlimited。可重复同名文件字段，实际可用的素材组合、数量、分辨率和时长由模型及账号权益决定。

```sh
curl --fail-with-body -sS "$base/v1/videos" \
  -H "Authorization: Bearer $key" \
  -H "Idempotency-Key: $(openssl rand -hex 16)" \
  -H "X-Higgsfield-Billing-Mode: unlimited" \
  -F model=seedance_2_5 -F 'prompt=参考画面构图、运镜和音乐节奏' \
  -F 'params={"mode":"omni_reference","duration":5,"resolution":"720p","aspect_ratio":"16:9","generate_audio":true}' \
  -F 'image_references=@scene.png' -F 'video_references=@motion.mp4' -F 'audio_references=@music.wav'
```

- 表单文件名使用模型目录的角色，如 `start_image`、`end_image`。JSON 使用 `"medias":[{"role":"video_references","data":"<文件字节的 Base64>"}]`。网关将文件上传到本任务选中的工作区。新角色每个文件上限 40 MiB，每次合计 64 MiB、50 个文件。
- Seedance 2.5 编辑使用 `mode=video_edit`，延长使用 `mode=video_extension` 和 `extension_mode=forward` 或 `backward`。提交草稿时设置 `draft=true`，完成后取响应的 `draft_id`。正式渲染传入同模型、目标 `resolution` 和 `draft_job_id`，网关使用草稿所属项目、账号和工作区。
- 每次请求跟踪一个上游生成结果。批量数量限 1，工作区选择和扣费字段由网关设置。
- `/content` 返回模型的成品。常规视频通常为 MP4，也可按响应的 `mime_type` 保存 WebM、MOV 或 EXR ZIP。

### 视频任务的 token 用量

`GET /v1/videos/{id}` 在任务完成时返回本次请求的文本提示词 token 数。网关使用开源 tiktoken-go 的 `cl100k_base` 在本地分词，主提示词和分镜中的提示词分别计数后相加。[tiktoken-go](https://github.com/tiktoken-go/tokenizer)

例如提示词为 `hello` 时，无论是否上传参考图或参考视频，用量都是 1。

```json
{
  "usage_source": "local_tokenizer",
  "usage": {
    "prompt_tokens": 1
  }
}
```

纯素材请求或仅用草稿 ID 生成正式视频时，提示词计数为 0。升级前保存的任务缺少单独的文本计数，查询时会省略 `usage`。

### 生成图片

```sh
image_request_id=$(openssl rand -hex 16)
curl --fail-with-body -sS "$base/v1/images/generations" \
  -H "Authorization: Bearer $key" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: $image_request_id" \
  -H "X-Higgsfield-Billing-Mode: unlimited" \
  -d '{"model":"gpt-image-2","prompt":"群山间的湖泊，清晨薄雾","size":"1024x1024","n":1,"response_format":"url"}'
```

返回 `data[0].url`，默认是有效期 1 小时的网关签名链接。配置对象存储公网地址后，已转存图片可返回无固定到期时间的桶对象链接。省略 `response_format` 时返回 `data[0].b64_json`。图片请求会等待生成完成，客户端需允许足够长的等待时间。

模型、画质、尺寸和可用素材角色见当前项目的 `GET /v1/models`。例如可在 `params` 中传入模型支持的 `resolution`、`seed` 或 `output_format`。顶层 `response_format` 决定响应使用链接或 Base64。

### GPT Image 2.5 和 2.6 参数

| 请求字段 | GPT Image 2.5 | GPT Image 2.6 |
|---|---|---|
| `model`、`variant` | `gpt_image_2_5`，可传 `variant=flare`（默认）或 `sunburst` | Sunburst 用 `gpt_image_2_6`（别名 `image_2_6`），Flare 用 `gpt_image_2_6_flare` |
| `prompt` | 文本，网关上限 32,000 个字符 | 同左 |
| `quality` | `low`、`medium`、`high`、`xhigh`、`max`。传 `auto` 时网关使用模型默认值，目前为 `low` | 支持左列五档及原生 `auto`，省略时默认为 `low` |
| `background` | `auto`、`opaque`、`transparent`，也可省略或传 `null` | 同左 |
| `resolution`、`aspect_ratio` | `1k`、`2k`、`4k`，默认 `1k`。比例可用 `auto`、`1:1`、`3:2`、`2:3`、`4:3`、`3:4`、`16:9`、`9:16`、`21:9`、`27:16`、`16:27`、`9:8`、`8:9`、`4:5`、`5:4` | 同左 |
| `size` | 网关把 `2048x1152` 转成 `2k` 和 `16:9`，模型按档位和比例出图 | 支持原生像素尺寸、`auto` 或 `null`。传像素尺寸时网关保留宽高，按需补上档位 |
| `params.output_format` | 需要交付 PNG、JPEG 时使用顶层 `output_format` | 原生 `png`、`jpeg`、`webp`、`gif`、`svg`，默认 PNG |
| `frame_count`、`frame_duration_ms` | 不支持动画帧设置 | GIF 支持 2–64 帧、每帧 20–2000 毫秒，均为整数。默认 9 帧、200 毫秒、288×288，每条边须为 16 的倍数 |
| `medias` / 表单参考图 | 最多 16 张，单张上限 40 MiB，合计 64 MiB。JSON 的 `medias` 数组接受角色 `image` 或 `image_references`，`data` 填 Base64。编辑表单可重复提交 `image`、`image[]` 或 `image_references` 文件字段 | 同左，原生 SVG 只支持无参考图生成 |

每个网关任务生成一个结果，`n` 和 `batch_size` 只接受 1。顶层 `response_format` 选 `url` 或 `b64_json`（默认）。顶层 `output_format` 可选 `native`、`png`、`jpeg`，指定 `jpeg` 后可用整数 `output_compression`（0–100，默认 100）。需要原生 GIF、SVG 或 WebP 时，在 2.6 的 `params.output_format` 中指定格式，并省略顶层 `output_format` 或填 `native`。网关仅提供非流式响应，`stream` 和 `partial_images` 可省略或分别传 `false`、`0`。顶层 `user` 是可选的客户端标识，不参与生成。

例如，2.5 生成 2K 横图可传 `{"model":"gpt_image_2_5","prompt":"生成一张古风漫画","quality":"high","size":"2048x1152","response_format":"url"}`。2.6 生成动图可传 `{"model":"gpt_image_2_6","prompt":"猫咪眨眼","params":{"output_format":"gif","size":"288x288","frame_count":9,"frame_duration_ms":200},"response_format":"url"}`。网页日志显示请求的尺寸或档位与比例，实际像素以返回的文件为准。[上游模型目录](https://github.com/higgsfield-ai/skills/blob/main/higgsfield-generate/references/model-catalog.md)

### 编辑图片

下面使用普通计费模式，可能消耗积分。单张图片可用 `image` 文件字段，多张参考图可重复提交模型支持的文件字段。

```sh
edit_request_id=$(openssl rand -hex 16)
curl --fail-with-body -sS "$base/v1/images/edits" \
  -H "Authorization: Bearer $key" \
  -H "Idempotency-Key: $edit_request_id" \
  -F model=gpt-image-2 \
  -F 'image=@input.png' \
  -F 'prompt=保留构图，把场景改成秋天' \
  -F size=1024x1024 -F n=1 -F response_format=url
```

同样返回 `data[0].url`。

### 使用 R2 直接下载成品

在管理台的「媒体代理与存储」选择「S3 兼容对象存储」，开启所需的图片或视频代理。S3 Endpoint 填账号的 `https://<ACCOUNT_ID>.r2.cloudflarestorage.com`，Bucket 单填桶名，Region 填 `auto`，开启路径式寻址。将已开放读取的桶根地址填入「对象存储公网地址」，例如绑定到桶的 `https://media.example.com`。Cloudflare 的 `r2.dev` 开发地址也可用于测试。「网关分享地址」可留空。

新完成的媒体由网关转存一次。图片生成和编辑传 `"response_format":"url"`，视频读取已完成任务响应中的 `url`。当视频的 `url_type` 为 `public_object` 时，该链接可直接从对象存储读取。需要转换输出尺寸或文件格式的图片会先将对应的成品保存到桶。持有公网对象链接的人可以下载，直到对象被删除或关闭其公开访问。历史 SVG 若缺少安全下载头，仍使用网关签名链接。

### 查看和清理任务日志

在管理台打开「图片任务」或「视频任务」，点击任务即可查看提交的参数、HTTP 响应状态和响应体。视频详情还会保留客户端首次查询到的终态响应。快照会省略媒体二进制、Base64 内容和链接签名，并限制长文本大小。升级前的任务仍可查看原有摘要。

可点击列表右侧的删除按钮清理单条已结束的任务，也可勾选多条后点击「删除所选」。确认后，网关会从任务原来使用的本地目录或对象存储中删除转存的成品和图片转换版本，再清理任务记录。对象存储凭据需要有删除对象的权限。文件清理失败时会保留日志，修复存储访问后可再次删除。SQLite 会复用删除日志释放的页。
