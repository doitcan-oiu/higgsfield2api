# 用 New API 接入 Higgsfield 视频网关

部署顺序是业务客户端 → New API → Go 网关 → 官方 Higgsfield MCP 工作区。团队成员使用自己的 New API 令牌。New API 渠道使用网关的轮询池密钥。通过网关管理台添加并授权账号后，网关会在就绪账号中轮流分配新任务。New API 按成员或令牌记账，Higgsfield 根据执行工作区和实际获准的 MCP 试用或积分结算。

## 安装任务插件

1. 在支持任务插件 API v1、`openai_video` 和任务用量定价的 New API 实例，以管理员身份打开「任务插件」，上传本目录的 [plugin.js](plugin.js) 并启用。
2. 新建「任务插件」渠道（类型 61），选择 `higgsfield2api`。Base URL 填从 **New API 服务进程** 能访问的 Go 网关地址，地址止于端口，例如同一 Docker 网络中网关服务名为 `gateway` 时填 `http://gateway:8080`。插件会追加 `/v1/videos`。默认部署的渠道密钥填网关 `.env` 中 `H2_API_KEY_POOL` 的值。
3. 在渠道勾选实际要用的模型，并把渠道和使用者令牌分配到同一 New API 分组。要分别绑定两套上游账号，可在 Go 网关建两个项目，分别在对应 New API 渠道中填各自的项目密钥，用分组决定哪些成员能用哪个渠道。
   若要固定扣费项目，为该分组配置唯一的上游项目。New API 的渠道重试可能把被拒绝的新请求发往同组其他渠道。
4. 在「模型定价」中打开相应模型及任务插件，保存本团队的价格。上传插件本身不会替实例设置价格。

New API 在安装插件时读取静态模型声明。附带的插件已列出当前发现的 70 个视频模型。要按自己的网关项目安装，或在 Higgsfield 新增模型后更新声明，在仓库根目录运行以下命令，再上传生成的 `/tmp/higgsfield-plugin.js` 并更新渠道模型。Go 网关直接读取上游的模型目录。

```sh
curl -fsS "$base/v1/models" -H "Authorization: Bearer $key" \
  | node integrations/newapi/build-plugin.mjs > /tmp/higgsfield-plugin.js
```

`base` 为网关地址，`key` 为该项目的网关密钥。普通视频请求的默认模型是 `seedance_2_5`。模型可用参数和素材角色见该项目的 `GET /v1/models`。试用账号提交使用 Unlimited。要在混合池中也限定整条请求只用 Unlimited，可通过支持 `requestHeaders` 的 New API 版本发送 `X-Higgsfield-Billing-Mode: unlimited`。

## 内部计费

插件上报 `requests`（每个视频任务为 1）和 `seconds`（提交时使用请求时长，完成时使用网关结果的时长）。对每个模型选择一种表达式。以下美元单价仅供测试，请替换为内部价格。

| 计费方式 | New API 任务用量表达式 | 示例结果（分组倍率为 1） |
| --- | --- | --- |
| 按成功任务收费 | `tier("standard", u("requests") * 0.10)` | 5 秒、10 秒均为 $0.10 |
| 按视频秒数收费 | `tier("standard", u("seconds") * 0.02)` | 5 秒 $0.10，10 秒 $0.20 |

New API 在创建任务时预扣，完成时结算，失败状态进入 New API 的退款流程。状态轮询和内容下载读取已创建的任务。要核对计费，在模型定价页用上表的 5 秒和 10 秒预览，再查看实际测试任务的消费日志、分组倍率、结算金额和任务 ID。

升级网关并安装 1.1.1 版插件后，视频查询响应的 `usage.prompt_tokens` 只统计提示词文本。`usage_source: "local_tokenizer"` 表示计数来自网关的本地分词器。空提示词返回 0。缺少纯文本计数的历史任务省略用量。Token 供调用者查看，渠道按任务数或秒数结算。

## 调用

将 `NEWAPI_URL` 设为 New API 站点根地址，`NEWAPI_TOKEN` 设为使用者的 New API 令牌。以下请求会提交一条实际的视频生成任务。

```sh
job=$(curl --fail-with-body -sS "$NEWAPI_URL/v1/videos" \
  -H "Authorization: Bearer $NEWAPI_TOKEN" \
  -F 'model=seedance_2_5' \
  -F 'prompt=一艘小船缓慢驶过平静的湖面' \
  -F 'seconds=5' -F 'size=1280x720')
video_id=$(echo "$job" | jq -er '.id')
curl --fail-with-body -sS "$NEWAPI_URL/v1/videos/$video_id" \
  -H "Authorization: Bearer $NEWAPI_TOKEN"
```

旧的首帧字段 `input_reference` 仍可使用。多模态请求可传 `-F 'params={"mode":"omni_reference","duration":5}'`、`-F 'video_references=@clip.mp4'`、`-F 'audio_references=@music.wav'` 等字段，同一个角色可以有多个文件。指定原生 `duration` 时省略 `seconds`。任务完成后即可下载视频。

```sh
curl --fail -sS "$NEWAPI_URL/v1/videos/$video_id/content" \
  -H "Authorization: Bearer $NEWAPI_TOKEN" -o video.mp4
```

如需查看媒体响应头，用同一地址和令牌发 `HEAD` 请求。插件为查询和二进制下载自动附加渠道的项目密钥。成员始终使用 New API 返回的公开任务 ID。

安装 1.2.0 版插件，启用网关视频转存并配置 R2 或 S3 的 Bucket 公网地址后，视频归档成功时，`GET /v1/videos/$video_id` 的 JSON 会包含 `url_type: "public_object"` 和 `url`。直接打开或下载该 `url` 即从对象存储读取原始文件，无需附加任何令牌。已在 New API 完成的历史任务读取当时保存的网关响应；响应中缺少公开对象地址时，可使用上面的 `/content` 下载入口。

## 本地检查

支持插件命令的 New API 可直接编译插件并重放 [fixtures.json](fixtures.json) 中的样例。这些样例使用虚拟数据，覆盖提交、图片引用、模型映射、扣费用量、状态和带鉴权的下载请求。

```sh
new-api plugin lint integrations/newapi/plugin.js
new-api plugin test integrations/newapi/plugin.js --fixture integrations/newapi/fixtures.json
```

协议与价格字段以 New API 的文档为准。[任务插件 API v1](https://github.com/QuantumNous/new-api/blob/main/pluginkit/v1.md) · [任务用量与计费](https://github.com/QuantumNous/new-api-docs-v1/blob/main/content/docs/en/plugins/billing.mdx)
