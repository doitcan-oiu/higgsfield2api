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

请求通过 `Authorization: Bearer <API Key>` 认证。生成请求可加 `X-Higgsfield-Billing-Mode: unlimited`，只使用 Unlimited 权益，不回退到积分；不加此头时可能消耗积分。

每次新生成使用新的 `Idempotency-Key`。超时后重试同一请求时复用原值；更换参数或计费模式时使用新值。

| 方法与路径 | 用途 |
|---|---|
| `GET /v1/models` | 查询模型列表 |
| `POST /v1/videos` | 创建视频任务，返回任务 ID |
| `GET /v1/videos/{id}` | 查询视频状态和进度 |
| `GET /v1/videos/{id}/content` | 下载已完成的视频 |
| `POST /v1/images/generations` | 文生图，同步返回结果 |
| `POST /v1/images/edits` | 上传一张参考图进行编辑，同步返回结果 |
| `GET /balance` | 查询账号余额与工作区信息 |

### 查询模型

```sh
curl -fsS "$base/v1/models" -H "Authorization: Bearer $key" | jq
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

| 视频模型 | 秒数 |
|---|---|
| `seedance_2_5`（默认） | 4–30 |
| `seedance_2_0` | 4–15 |
| `kling3_0_turbo` | 5 或 10 |

`prompt` 必填。尺寸支持 `1280x720`、`720x1280`、`1920x1080`、`1080x1920`；Seedance 还支持 `854x480`、`480x854`。省略模型、尺寸和时长时，默认为 Seedance 2.5、720p、4 秒。实际可用规格取决于账号权益。

图生视频使用 `multipart/form-data`：移除 `Content-Type: application/json` 请求头和 `-d`，把参数改为 `-F model=...` 等表单字段，并增加 `-F 'input_reference=@frame.png'`。参考图支持单张 PNG、JPEG、WebP，最大 10 MiB。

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

图片模型支持 `gpt-image-2`、`nano_banana_pro`、`nano_banana_2`；尺寸支持 `auto`、`1024x1024`、`1536x1024`、`1024x1536`，每次仅生成一张。GPT Image 2 的 `quality` 可选 `auto`、`low`、`medium`、`high`。

### 编辑图片

下面使用普通计费模式，可能消耗积分。上传单张 PNG、JPEG 或 WebP，最大 10 MiB：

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
