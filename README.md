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

状态为 `completed` 后下载：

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

`GET /v1/videos/{id}` 在任务完成时返回网关本地计算的用量。例如提示词为 `hello`，附一张 1280×960 参考图，生成 5 秒 1280×720 视频时，响应包含以下字段。

```json
{
  "usage_source": "estimated",
  "usage": {
    "prompt_tokens": 698,
    "completion_tokens": 108000,
    "total_tokens": 108698
  }
}
```

- `prompt_tokens` 包含文本和参考图。网关用开源 [tiktoken-go](https://github.com/tiktoken-go/tokenizer) 的 `cl100k_base` 编码对原始提示词离线分词。每张参考图分别采用豆包 Seed 2.0 图片理解的像素估算法，网关取 `min(ceil(图片宽 × 图片高 / 1764), 1280)`。示例中，文本占 1 个 token，图片占 697 个。[方舟图片理解文档](https://docs.volcengine.com/docs/ark/image-understanding?lang=zh)
- `completion_tokens` 按 `(所有输入视频总秒数 + 输出视频秒数) × 输出宽 × 输出高 × FPS / 1024` 估算，再四舍五入。优先使用任务结果中的时长、宽高、帧率，缺失时使用可确定的请求参数或模型预设，默认帧率为 24。音频参考文件不计入视频秒数。Seedance 含视频输入时还可能有官方最低计费用量，其他模型也可能采用不同的计费规则。[方舟估算公式](https://console.volcengine.com/ark/region:cn-beijing/docs/model-pricing) · [输出尺寸表](https://console.volcengine.com/ark/region:cn-beijing/docs/create-video-generation-task-api)
- `total_tokens` 为输入与输出之和。输入视频时长、自适应输出尺寸或时长无法确定时，仅返回已知部分。没有保存输入计数的历史任务可返回输出估值。以上为网关统计，实际结算以服务商账单为准。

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

返回 `data[0].url`，可直接下载，有效期 1 小时。省略 `response_format` 时返回 `data[0].b64_json`。图片请求会等待生成完成，客户端需允许足够长的等待时间。

模型、画质、尺寸和可用素材角色见当前项目的 `GET /v1/models`。例如可在 `params` 中传入模型支持的 `resolution`、`seed` 或 `output_format`。顶层 `response_format` 决定响应使用链接或 Base64。

### 编辑图片

下面使用普通计费模式，可能消耗积分。旧字段 `image` 接受单张 PNG、JPEG 或 WebP，最大 10 MiB。使用模型的原生素材角色时可传多个文件。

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
