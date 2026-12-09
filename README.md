# Higgsfield2API

Go 网关提供 OpenAI Images 和 Videos 风格的 HTTP 接口。每个账号的 worker 连接官方 `https://mcp.higgsfield.ai/mcp`，通过 `generate_image` 或 `generate_video` 提交任务，再用 `job_status` 查询进度。图像请求直接返回图片数据或下载链接，视频请求先返回任务 ID。

## Docker 启动

在项目目录运行以下命令，启动网关 `gateway` 和账号池 `worker-pool`。首次初始化会在权限为 0600 的 `.env` 中生成三把密钥。镜像支持 Linux amd64、arm64 和这两种架构上的 Docker Desktop。镜像中只需网关自己的可执行文件。

```sh
./scripts/init-env.sh
docker compose up -d --build
docker compose ps
curl -fsS http://127.0.0.1:8080/healthz
```

服务健康表示 HTTP 服务已启动。首次使用时在管理台点击「添加账号」，用 Higgsfield 账号授权。如果 macOS 终端刚安装 Docker Desktop，找不到 `docker` 命令，可先执行 `export PATH="/Applications/Docker.app/Contents/Resources/bin:$PATH"`。

| 默认密钥 | 谁使用 | 用途 |
|---|---|---|
| `H2_API_KEY_POOL` | 图像、视频客户端或 New API 渠道 | 填在客户端的 API Key 字段，生成图像、提交或查询视频任务并下载结果 |
| `H2_ADMIN_KEY` | 管理员 | 登录网页管理台，管理账号、日志和调度设置 |
| `H2_POOL_TOKEN` | 网关与账号池容器 | Compose 自动注入，用于验证网关发给账号池的内部请求 |

这三把密钥均由本地生成。Higgsfield 账号凭据由后续的网页 OAuth 授权产生，每个账号单独存放。

**从 CLI 版升级**　先让在途任务完成，再用同一个 Compose 项目和原数据卷重建。已有账号在「账号管理」逐个点击「重新授权」，只需为 MCP 授权一次。网关保留原 SQLite 记录和账号目录，MCP 客户端及令牌单独存放。曾使用 A/B 专属密钥的部署如需访问历史视频，还需保留相应项目配置和密钥。

## Web 管理台

管理台首次打开默认使用原版深色主题，右上角可切换并记住个人偏好。打开 [本机管理台](http://127.0.0.1:8080/admin/)，使用项目 `.env` 中的 `H2_ADMIN_KEY` 登录。在 macOS 终端可以直接复制到剪贴板。

```sh
sed -n 's/^H2_ADMIN_KEY=//p' .env | pbcopy
```

管理台包括以下操作。

| 页面 | 操作 |
|---|---|
| 运行概览 | 按 24 小时或 7 天查看图片和视频的任务状态、成功率、平均完成耗时和提交趋势。媒体存储列出两类任务的已存文件数、总大小、等待数和待重试数。账号负载支持按账号 ID 或邮箱搜索、分页查看 |
| 账号管理 | 通过 OAuth 添加账号，查看身份、工作区和余额，移除已添加的账号。多账号登录时核对官方授权页面上的身份 |
| 图片任务 | 按账号、状态或任务 ID 查询；已完成任务的详情提供可打开、可复制的成品链接 |
| 视频任务 | 查看生成进度及失败原因；已完成任务的详情提供可打开、可复制的成品链接 |
| 事件日志 | 按级别、账号、事件或任务 ID 筛选最近约两万条事件。可删除单条或勾选的多条日志，任务历史独立保存 |
| 调度设置 | 分别设置图片和视频的媒体代理、存储目标与网关分享地址，也可配置 MCP 网络代理、生成并发和轮询。多人同时修改同一项设置时会提示刷新 |

**从网页增加账号**\
点击「账号管理 → 添加账号 → 复制链接」，在你选择的本机浏览器配置文件中打开。选定 Higgsfield 身份并同意授权后，worker 使用该账号独立的 PKCE 校验值换取 MCP 令牌。授权资料保存在账号私有目录 `~/.config/higgsfield-mcp/`。单个工作区会自动选择，多个工作区尚未选定时，在账号详情选一次。账号就绪后即可通过 `H2_API_KEY_POOL` 调用。

从网页添加的账号可以在列表中删除。确认后，网关移除本地凭据和账号进程，保留已生成任务的历史。有在途任务时会提示等待。取消或放弃首次授权时，系统会清理未完成的临时账号。取消已有账号的重新授权会保留账号。

新授权使用 `http://127.0.0.1:8766/callback`，已有外部注册客户端继续使用 `http://localhost:8766/callback`。网关按一次性 OAuth state 把回调送回发起登录的账号。账号池一次处理一个网页授权，管理台支持取消和重新获取链接。管理台会话使用 HttpOnly Cookie，有效期 12 小时，网关重启后需重新登录管理台。

默认授权流程对齐 `higg插件打包-0.1.7` 中的 Electron 桌面程序：以 `https://claude.ai/oauth/claude-code-client-metadata` 作为 CIMD `client_id`，使用 `https://higgsfield.ai/_clerk/oauth/authorize` 与 `/oauth/token`，配合 PKCE S256、`openid email offline_access` 和 `resource=https://mcp.higgsfield.ai/mcp`。MCP 初始化使用 `claude`、版本 `1.0`、协议 `2024-11-05`，收到会话 ID 后继续携带，并发送初始化完成通知。

**从旧动态注册版本升级**：在管理台为已有账号执行一次「重新授权」，新客户端身份随新令牌生效。升级前的凭据继续使用原授权服务器刷新，只有重新授权成功后才替换；取消或授权失败会保留原凭据。

`H2_MCP_CLIENT_ID` 可覆盖默认客户端：HTTPS 元数据地址使用上述 Clerk/CIMD 流程与 IP 回调；普通已注册客户端 ID 使用 `mcp.higgsfield.ai/oauth2` 与 localhost 回调，并可配置 `H2_MCP_CLIENT_SECRET`。CIMD 客户端不配置共享密钥。外部客户端需要支持对应回调地址。最终是否可用 Unlimited，以 Higgsfield 返回的账号和客户端权益为准。

**远程 Docker** 可先建立 SSH 隧道，再在本机打开相同的管理台地址。下面以网关的默认端口为例。

```sh
ssh -L 8080:127.0.0.1:8080 -L 8766:127.0.0.1:8766 user@server
```

Web 授权和切换工作区之前，网关会原子检查该账号在途任务并暂时停止接新单。请在该账号的在途任务完成后更换身份或工作区。账号详情页可以查看身份、计费工作区和余额。

账号列表保留套餐名称，例如 `Ultra`。订阅处于试用期时会显示「Ultra 试用」。如果 Higgsfield 只返回套餐名称，可在「管理账号」中为当前工作区和套餐添加或撤销试用标记。详情会注明标记来源。标记为试用的工作区只参与免费生成。试用标记到期后停止用该试用权益接单。管理员撤销标记或上游明确报告已转为正式订阅后，工作区才可加入积分调度。

### 如何判断 MCP 能否免费生成

在「管理账号」查看「MCP 免费生成额度」。Higgsfield 的 `models_explore` 使用 `unlim=true` 筛选支持免费试用的普通模型 ID，模型记录的 `supports_unlim` 表示模型能力，顶层的 `unlim.available` 表示当前调用方能否使用额度。上游生成工具通过 `use_unlim` 选择计费通道。网关自动结合工作区权益与请求参数调度；当没有可用试用账号时，普通请求可使用正式订阅账号的积分。网页套餐内的 Unlimited 和 MCP 客户端的可用额度可分别核对。[Higgsfield MCP 与网页计费说明](https://higgsfield.ai/creator-hub/help-center/integrations/what-is-higgsfield-mcp)

图片和视频接口可加请求头 `X-Higgsfield-Billing-Mode: unlimited`。网关优先分配已报告免费额度的账号；工作区已就绪但额度未知或显示不可用时，也可向官方发出一次仅限 Unlimited 的请求。生成请求按 Electron 参考程序使用对象形式的 `params`，明确发送 `count=1`、`use_unlim=true`。仅限 Unlimited 的请求不会改为付费请求。明确的权益拒绝会写入任务日志，实际消耗为 0。普通模式与仅限 Unlimited 模式请使用不同的幂等键。

「图片任务」「视频任务」和关联事件展示每个任务的实际消耗积分。网关按上游任务 ID 读取 `job_status` 回执中的 `generation.payment.credits`，保留小数。运行中的任务若尚无数值显示「待结算」，已结束且缺少扣费记录则显示「上游未提供」。确认在生成前拦截的请求记录为 0 积分。

### 72 小时 MCP 试用

Higgsfield 公布了在 Claude 连接器中开通的三天试用，官方列出的试用视频模型包括 Seedance 2.0 和 Seedance 2.5。试用需要绑卡，到期会按官方条款自动续费。网关读取已授权工作区的权益，没有开通、续费或购买积分的操作。普通 Free 套餐、网页 Unlimited 和 MCP 试用分别以官方为该客户端和工作区返回的权益为准。请在账号详情核对「MCP 试用」及上游提供的到期时间。[官方试用与积分说明](https://higgsfield.ai/blog/Generate-AI-Videos-From-Claude-with-Higgsfield-MCP)

默认请求先在匹配模型、参数且有并发空位的试用账号中轮询。网关按工作区缓存官方返回的图片和视频免费模型目录，并检查分辨率、画质和输入类型。纯文生视频可尝试 Seedance 2.0 的 720p（4–15 秒）及 Seedance 2.5 的 480p、720p（4–30 秒），横竖屏均可。具体权益由官方确认。

没有可用试用账号时，普通请求会从可用的正式订阅账号中轮询，按积分结算。如果官方明确拒绝一个免费请求并确认未接单，网关保留任务 ID，先尝试下一个匹配的试用账号，再尝试正式订阅。转交事件 `job.trial_fallback` 记录原试用账号和 0 积分。上游返回限流、提交超时或收据含糊时，网关停止转交。仅限 Unlimited 的请求始终走免费通道。

要用 Seedance 2.5 测试 720p 免费资格，请在 `POST /v1/videos` 时同时指定 `model=seedance_2_5`、`size=1280x720`（竖屏用 `720x1280`）和请求头 `X-Higgsfield-Billing-Mode: unlimited`。网关会把这次文生视频请求以 `resolution=720p`、`use_unlim=true` 发给 MCP，由官方判断当前客户端和账号能否使用这项权益。网页活动中的 Ultra 月付 720p 优惠有独立的有效期与使用渠道。[Higgsfield 官方活动规格](https://higgsfield.ai/blog/higgsfield-7-day-unlimited-bonus)

图像请求共用同一套试用优先调度。纯文本生成可选 Nano Banana Pro、Nano Banana 2 或 GPT Image 2。GPT Image 2 在 `auto`、`low` 和 `medium` 质量下匹配试用；`auto` 按 EXE 省略 `quality`，由上游使用默认质量。图像编辑和 GPT Image 2 的 `high` 质量由订阅工作区接单。具体权益仍由 Higgsfield 按当前账号、工作区和客户端确认。

例如，向 `POST /v1/videos` 提交以下参数即可匹配 Seedance 2.0 试用路由。混合账号池在没有匹配试用容量时可能使用订阅积分。

```json
{"model":"seedance_2_0","prompt":"晨光下的湖面","size":"1280x720","seconds":"5"}
```

### MCP 代理

在「调度设置 → 全局代理」选择「使用代理」并保存地址。全局初始设置为直连。新账号和已有账号默认跟随全局，也可以在「账号管理 → 管理账号 → 账号代理」为单个账号选择「私有代理」或「直连」。希望首次登录就使用指定线路时，点击「指定代理添加」，选好模式再获取授权链接。

从协议下拉框选择 HTTP、HTTPS、SOCKS5 或 SOCKS5H，在「地址」填写主机名或 IP，在「端口」填写代理的监听端口。端口留空时，HTTP 使用 80，HTTPS 使用 443，两种 SOCKS 协议使用 1080。「账号」和「密码」都是可选项。使用匿名代理时将两项留空。需要认证时直接填写原值，包括密码里的 `@`、`:` 或 `%` 等字符。

例如，代理运行在 Mac 的 7890 端口时，在 Docker Desktop 中可选择 HTTP，地址填 `host.docker.internal`，端口填 `7890`。[Docker Desktop 网络说明](https://docs.docker.com/desktop/features/networking/networking-how-tos/)

保存后从下一次 MCP 调用开始生效。已打开的授权链接沿用生成链接时的线路，浏览器登录页使用该浏览器的网络，本机 OAuth 回调始终直连。代理设置保存在网关 SQLite 数据卷。管理台回显协议、地址和端口，用「已保存」表示此代理配置了认证。可点击「清除已保存的认证」并保存，改为匿名连接。更换代理时，按新代理的要求填写认证信息。切换到「跟随全局」或「直连」并保存会清除此账号的私有代理配置。

### 媒体代理、存储与分享

打开「调度设置 → 媒体代理与存储」。**代理图片**和**代理视频**默认均关闭，可按需单独开启，两类媒体共用一个存储位置。开启后，新完成的对应任务会自动转存原始媒体。对于较早完成的任务，首次通过接口读取结果或在任务详情点击「获取分享链接」时会按需转存，前提是上游文件仍可下载。

任务列表不加载成品，图片和视频任务详情只显示成品链接。点击「打开链接」后才加载文件，访问需要管理台登录会话。网关优先读取已转存的文件；关闭转存时由网关代取仍可访问的原文件。对外分享使用下文的签名链接。

| 存储位置 | 配置 |
|---|---|
| 本地存储 | 文件保存在网关容器的 `/data/media`，由 Compose 的 `gateway-data` 命名卷持久化 |
| S3 兼容对象存储 | 填写网关可达的服务端点、Bucket、签名区域和具有对象读写权限的访问密钥。Bucket 可以保持私有，网关负责读取并响应下载 |

Cloudflare R2 的 Region 可填 `auto`。阿里云 OSS 使用对应地域的 S3 兼容端点，并保持「路径式寻址」关闭。MinIO 等使用端点路径区分 Bucket 的部署可以开启「路径式寻址」。管理台只显示密钥是否已配置。同一端点的密钥留空即沿用，更换端点时需重新填写两项密钥。[R2 S3 兼容说明](https://developers.cloudflare.com/r2/api/s3/api/) · [阿里云 OSS 兼容说明](https://www.alibabacloud.com/help/en/oss/developer-reference/compatibility-with-amazon-s3)

要对外分享，在「网关分享地址」填写接收方可访问的网关地址，例如 `https://media.example.com`。Docker Compose 默认只发布到本机。对外域名需要通过 HTTPS 反向代理指向网关的 8080 端口。留空会使用当前请求的地址，所以从本机访问管理台时生成的链接通常只在本机有效。

在「图片任务」或「视频任务」打开已完成任务，点击「获取分享链接」并复制。链接有效期为 **1 小时**，接收方持链接即可下载，无需项目密钥，看到的是网关域名。过期后可在任务详情更新链接。更换存储位置后，新任务写入新位置，已转存文件仍从原位置读取。请保留原数据卷或 Bucket 及其可用凭据。如果旧位置写入失败，请启用该类型并保存新的存储位置，然后在这条任务的详情中点击「获取分享链接」，网关会改用当前目标重试。

## 接口

本机 Base URL 为 `http://127.0.0.1:8080/v1`。客户端使用 `Authorization: Bearer <项目密钥>` 请求网关，模型名称可通过 `GET /v1/models` 查询。

| 方法与路径 | 行为 |
|---|---|
| `GET /v1/models` | 列出网关启用的图像和视频模型 |
| `POST /v1/images/generations` | 接受 JSON，按照提示词生成图像，同步返回结果 |
| `POST /v1/images/edits` | 接受 multipart 表单，以上传的单张参考图和提示词生成结果 |
| `POST /v1/videos` | 接受 JSON 或 multipart 表单，等待上游接单后返回网关任务 ID |
| `GET /v1/videos/{id}` | 读取状态、时长和进度。启用视频代理后，转存期间保持 `in_progress`，并返回 `media_status`。文件可下载时返回 `completed`、1 小时有效的 `url` 和 Unix 秒时间戳 `expires_at` |
| `GET /v1/videos/{id}/content` | 使用项目密钥下载视频，支持 HEAD 和 Range |
| `GET /v1/media/{id}/content` | 使用网关签发的完整分享链接下载已转存的原始图片或视频，支持 HEAD 和 Range |
| `GET /balance` | 查询当前密钥所绑定账号的计费工作区信息，在网关根路径下 |

### 图像生成与编辑

图像接口使用 OpenAI Images 的请求与响应结构。成功时，`created` 是 Unix 秒时间戳，`data` 含生成结果。默认情况下，`data[0].b64_json` 可直接解码为 PNG 文件。在本项目目录先执行 `. ./.env` 和 `export H2_API_KEY_POOL`，安装 Python 的 `openai` 包后即可运行以下示例。真实请求可能消耗执行账号的积分。[OpenAI Images 生成接口](https://developers.openai.com/api/reference/resources/images/methods/generate)

```python
import base64
import os
import uuid
from pathlib import Path

from openai import OpenAI

client = OpenAI(
    base_url="http://127.0.0.1:8080/v1",
    api_key=os.environ["H2_API_KEY_POOL"],
)
result = client.images.generate(
    model="gpt-image-2",
    prompt="从空中俯瞰群山间的湖泊，清晨，有薄雾",
    size="1024x1024",
    n=1,
    extra_headers={"Idempotency-Key": str(uuid.uuid4())},
)
Path("lake.png").write_bytes(base64.b64decode(result.data[0].b64_json))
```

| 图像参数 | 支持的值 |
|---|---|
| `model` | `gpt-image-2`（默认，亦接受 `gpt_image_2`）、`nano_banana_pro`、`nano_banana_2` |
| `size` | `auto`（默认，请求正方形并保留上游尺寸）、`1024x1024`、`1536x1024`、`1024x1536`。指定尺寸时，网关按对应比例生成并将结果调整为所选像素数 |
| `quality` | GPT Image 2 接受 `low`、`medium`、`high` 和 `auto`（默认，省略上游 quality 参数）。Nano Banana 接受 `auto` |
| `n` | 每次生成 1 张 |
| `output_format` | `png`（默认）、`jpeg` |
| `output_compression` | JPEG 的编码质量，接受 0–100 的整数 |
| `response_format` | `b64_json`（默认）、`url`。选择 `url` 时，`data[0].url` 是 1 小时内可直接下载的网关签名地址 |

编辑图像时，使用 `image` 或 `image[]` 字段上传一张 PNG、JPEG 或 WebP 文件，大小上限为 10 MiB，单边最多 8192 像素，总像素数最多 16777216。此接口支持使用整张参考图进行编辑。例如，沿用上面的客户端，把已有的 `lake.png` 改成秋景。[OpenAI Images 编辑接口](https://developers.openai.com/api/reference/resources/images/methods/edit)

```python
with open("lake.png", "rb") as source:
    result = client.images.edit(
        model="gpt-image-2",
        image=source,
        prompt="保留原构图，把山林改为深秋的橙红色",
        size="1024x1024",
        extra_headers={"Idempotency-Key": str(uuid.uuid4())},
    )
Path("autumn.png").write_bytes(base64.b64decode(result.data[0].b64_json))
```

当前版本提供非流式响应和整图编辑，背景由模型自动处理。图像与视频共用账号池、代理和并发配额。客户端超时后重试同一请求时，复用首次发送的 `Idempotency-Key` 值。

### 视频生成与下载

视频接口支持创建、查询和内容下载。OpenAI 已于 2026-09-24 下线其托管 Videos API，本项目的请求由本地网关交给 Higgsfield。可使用仍保留 Videos 客户端的 SDK 或直接通过 HTTP 调用。[OpenAI Videos 接口参考](https://developers.openai.com/api/reference/resources/videos)

使用官方 Node SDK `openai@6.15.0` 时，在启动客户端前从 `.env` 导出 `H2_API_KEY_POOL`。下面使用订阅工作区的示例可能消耗积分。

```js
import OpenAI from 'openai'

const client = new OpenAI({
  apiKey: process.env.H2_API_KEY_POOL,
  baseURL: 'http://127.0.0.1:8080/v1',
})
const job = await client.videos.create({
  model: 'seedance_2_5', prompt: '日出时，一只白鹭从湖面起飞',
  size: '1280x720', seconds: '4',
})
const current = await client.videos.retrieve(job.id)
console.log(current.id, current.status)
// 轮询至 completed 后使用 await client.videos.downloadContent(job.id) 下载视频。
```

`prompt` 必填。新请求省略模型时使用 `seedance_2_5`，默认 4 秒、`1280x720`。Higgsfield 已停用 `seedance1_5`。新请求显式指定该模型会返回 HTTP 400。历史任务可继续按原任务 ID 查询，也可用原幂等键和原参数取回。支持横竖屏 720p 和 1080p，可选尺寸为 `1280x720`、`720x1280`、`1920x1080`、`1080x1920`。Seedance 2.0 和 2.5 另接受 480p 的 `854x480`、`480x854`。以下是本版网关开放的时长，实际可用性取决于当前工作区。

| 模型 | 可选秒数 | 默认秒数 |
|---|---|---|
| `seedance_2_0` | 4–15 | 4 |
| `seedance_2_5` | 4–30 | 4 |
| `kling3_0_turbo` | 5、10 | 5 |

这个示例使用订阅工作区提交生成任务，可能消耗 Higgsfield 积分。`Idempotency-Key` 代表一次生成意图。重试同一条请求时复用原值，要创建新视频时更换。需要首帧时在表单追加 `-F 'input_reference=@frame.png'`，支持 PNG、JPEG、WebP 单张最多 10 MiB。

```sh
. ./.env
base=http://127.0.0.1:8080/v1
key="$H2_API_KEY_POOL"
request_id=$(uuidgen)

job=$(curl --fail-with-body -sS "$base/videos" \
  -H "Authorization: Bearer $key" \
  -H "Idempotency-Key: $request_id" \
  -F model=seedance_2_5 -F seconds=4 -F size=1280x720 \
  -F 'prompt=晨光下，一只白鹭从湖面起飞')
id=$(printf '%s' "$job" | jq -er .id)

curl -fsS "$base/videos/$id" -H "Authorization: Bearer $key"
```

看到 `status=completed` 后，可用创建任务时的项目密钥下载。开启视频代理时，转存仍在进行的下载请求可能返回 `503`，按 `Retry-After` 稍后重试即可。转存就绪后，查询接口也会返回可以直接分享的 `url`。

```sh
curl --fail -sS "$base/videos/$id/content" \
  -H "Authorization: Bearer $key" -o "$id.mp4"
```

## 多账号隔离与轮询

账号 worker 在同一个容器中使用独立 Linux UID/GID、0700 的主目录和单独的 MCP 客户端。OAuth 令牌及选定的上游身份按账号隔离。网关使用内部网络调用 worker，SQLite 保存账号注册表、调度游标、幂等记录以及每个任务的执行账号。备份时需同时保留 `gateway-data` 和 `pool-accounts` 两个命名卷。

默认可注册 256 个动态账号，最多同时保留 16 个动态账号进程，空闲进程会回收，需要时会用原凭据重新启动。可在 `.env` 通过 `H2_POOL_MAX_ACCOUNTS` 与 `H2_POOL_MAX_LIVE` 调整这两项，并运行 `docker compose up -d worker-pool` 更新。网关生成并发和状态轮询并发可在「调度设置」独立调整。

[config.json](config.json) 默认每个账号最多同时运行 1 个任务，全局最多 2 个。容量已满时返回 `429` 和 `Retry-After`。默认对每个未完成任务间隔 8 秒查询，遇到临时故障在原账号退避。提交阶段收到上游限流、余额不足、超时等错误时，将结果返回调用方。若上游可能已经接单但未返回任务 ID，网关返回带 ID 的 failed 任务及 submission_unknown 错误，提示核查对应账号的生成历史，以避免二次扣费。按各账号实际额度设置上限。[Higgsfield 使用条款 1.5](https://higgsfield.ai/terms-of-use-agreement)

若任务长时间停在排队状态，用 `docker compose logs gateway` 查询该任务 ID。若日志提示登录已过期，请重新授权原 worker，并选择原工作区。网关在恢复访问后继续轮询。

配置文件中的并发与间隔只用于调度策略首次初始化，之后以管理台保存的 SQLite 配置为准。普通 `docker compose down` 会保留命名卷，`down -v` 会删除任务记录和登录凭据。

## 接入 New API

项目附带视频任务插件，可把网关的视频模型接入 New API，按次或按秒做内部计费。同一台主机上，若 New API 也在 Docker 内，可将其容器接入仅网关可见的客户端网络，示例为 `docker network connect higgsfield2api_clients NEW_API_CONTAINER`（默认 Compose 项目名）。在渠道 Base URL 填 `http://gateway:8080`，渠道密钥填 `H2_API_KEY_POOL` 的值。账号池通过单独的网络与网关通信。[New API 插件、价格表达式与验证方法](integrations/newapi/README.md)

## 项目结构

- `web/src/styles`、`web/src/components/layout` 和 `web/src/components/ui` 使用 shadcn-admin 原版主题、布局及组件。`web/src/business` 接入网关导航和管理会话，`web/src/features` 存放账号、任务、日志与调度页面，`web/src/lib/api.ts` 定义网关接口。构建前按固定上游版本校验引入的文件。[上游版本和许可](web/legal/NOTICE.md)
- `backend/service` 负责 HTTP 接口、调度、worker 通信和 MCP 传输、工具调用及凭据刷新，`backend/adminrepo` 提供管理视图与审计日志，`backend/adminsession` 管理浏览器会话，`backend/internal/workerlogin` 定义网页授权的回调契约。
- Compose 中的 `gateway` 提供编译好的静态资源和同源管理 API，`worker-pool` 按账号隔离 MCP 客户端。开发环境可在 `web` 目录执行 `npm ci && npm run dev`，Vite 会把管理 API 请求代理到本机网关。

网关使用 SQLite（WAL 模式）。数据库文件为容器中的 `/data/jobs.db`，由 Compose 的 `gateway-data` 命名卷持久化。账号池的内部 UID 映射也存储在 SQLite，路径为 `pool-accounts` 卷中的 `state/accounts.db`。提交时在一个事务内确定项目的下一个可用账号、检查容量并持久化任务；状态查询按执行账号和下次应查时间使用索引，全局与每个账号分别限制正在执行的查询数。账号收到上游 429 后进入至少 30 秒冷却，期间暂停该账号的生成和状态查询；冷却截止时间随 SQLite 持久化。其他临时查询错误按任务退避。降低并发或重启后，已接受任务继续绑定原账号。

## 开发验证

```sh
go test -race ./...
go vet ./...
docker compose config --quiet
```

Go 测试使用临时 SQLite、模拟上游和媒体文件，适合在无 Higgsfield 凭据时验证。实际生成需要在对应 worker 完成授权并选定有对应权益的工作区。

模拟并发回归可单独运行 `go test ./backend/service -run TestSchedulerLoad -count=1 -v`。用 32 个并发提交者、4 个模拟账号验证 320 个新任务和 320 次幂等重放，检查均衡分配、轮询上限与无重复生成。此用例衡量调度行为，真实上游吞吐量受工作区额度、MCP 服务和模型耗时影响。
