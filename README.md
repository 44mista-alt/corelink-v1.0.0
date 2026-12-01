# corelink

OpenAI 兼容的 Chat Completions 转发服务（Go，仅标准库）。

## 快速开始

```bash
cp .env.example .env     # 填 SVC_TOKEN、UPSTREAM_URL、UPSTREAM_KEY
make test
make build && ./bin/corelink        # 或 docker compose up -d --build
```

生成随机值：`make token`，或 PowerShell：
`[Convert]::ToBase64String((1..32|%{Get-Random -Max 256})).TrimEnd('=').Replace('+','-').Replace('/','_')`

## 接口（标准 OpenAI 兼容）

| 方法 | 路径 | 说明 |
|---|---|---|
| POST | `/v1/chat/completions` | 对话，请求/响应与 OpenAI 完全一致 |
| GET | `/v1/models` | 模型列表（缓存 5 分钟，失败回退旧缓存；可用 `MODELS` 固定） |
| GET | `/status` | 需令牌；配置是否就绪 + 运行指标；不就绪时 503 |
| GET | `/healthz` | 免令牌，只返回 `ok`，给容器编排探活 |

鉴权：`Authorization: Bearer <SVC_TOKEN>`，错误返回 OpenAI 格式 401。任何 OpenAI SDK 直接用：

```python
client = OpenAI(base_url="https://你的域名/v1", api_key=SVC_TOKEN)
```

令牌常量时间比较，少于 24 字符拒绝启动，可逗号分隔多个便于轮换。错误信息和响应头里不出现上游名称/地址。
令牌请用 32 字节以上随机值，不要提交到仓库——这是防止额度被盗用的关键。

## 参数传递

- 未知字段（`response_format`、`seed`、`logprobs`、`user`……）原样透传给上游。
- 校验：`temperature` 0–2，`top_p` 0–1，`max_tokens` 正整数，`stop` 字符串或 ≤4 个，`tools` ≤128，
  `tool_choice` 必须合法，`tool` 消息必须带 `tool_call_id`；失败 400，`error.details` 列出全部问题。
- `max_completion_tokens` = `max_tokens` 别名；`developer` 角色等同 `system`；省略 `model` 用 `DEFAULT_MODEL`。
- 限制：单条消息 100 万字符，最多 500 条消息，默认 `max_tokens` 4096。

## 工具调用

OpenAI 格式模型：`tools` / `tool_choice` / `parallel_tool_calls` 原样透传，流式增量原样转发。

`anthropic/*` 模型（`ANTHROPIC_MODE=messages`）自动转换：

| OpenAI | Anthropic |
|---|---|
| `tools[].function{name,description,parameters}` | `tools[]{name,description,input_schema}` |
| `tool_choice: auto / required / none / {function}` | `auto / any / none / {type:tool,name}` |
| `parallel_tool_calls: false` | `disable_parallel_tool_use: true` |
| assistant `tool_calls` | `tool_use` 块（保留 id） |
| `role: tool` | `tool_result`；连续多个合并到同一 user 轮次 |
| `image_url` | `image` 块 |
| `stop` | `stop_sequences` |
| `stop_reason` max_tokens / tool_use / refusal | `finish_reason` length / tool_calls / content_filter |

流式：文本实时转发；工具调用在结尾先发一片 `tool_calls`（finish_reason 为 null），再发一片只带
`finish_reason`；`stream_options.include_usage` 追加 usage 片；最后 `data: [DONE]`。

## 超时与心跳保活

| 变量 | 默认 | 作用 |
|---|---|---|
| `NONSTREAM_TIMEOUT` | 300s | 非流式总时限（含重试），超时 504 |
| `STREAM_IDLE_TIMEOUT` | 300s | 流式期间上游最长静默，超时发错误片 + `[DONE]` |
| `STREAM_MAX_DURATION` | 30m | 单个流式请求上限 |
| `HEARTBEAT_DELAY` | 10s | 上游这么久没响应就开始保活 |
| `HEARTBEAT_INTERVAL` | 15s | 每静默这么久发一次心跳 |
| `NONSTREAM_HEARTBEAT` | true | 非流式也保活 |

- 流式心跳：SSE 注释 `: keepalive`，SSE 客户端自动忽略。
- 非流式心跳：在 JSON 前写 `\n`（合法 JSON 前导空白），防止代理 60–100s 空闲超时切断 300s 请求。
- 心跳开始后状态码已是 200（响应头 `X-Keepalive: 1`），之后的错误写在 body 的 `error` 字段里，
  调用方需检查 body。要严格状态码可设 `NONSTREAM_HEARTBEAT=false` 并把代理超时调到 ≥300s。

## 重试与错误

- 网络错误、408/409/429/5xx/529 自动重试（默认 2 次，指数退避 + 抖动，遵守 `Retry-After`），
  只在尚未向客户端输出时重试。
- 上游 401/403 → 502 `upstream_auth_failed`。
- 错误统一为 `{"error":{"message","type","code"}}`，内部网络细节只进日志。
- `MAX_CONCURRENCY` > 0 时超出请求 429。客户端断开立即取消上游请求。

## 运维

- 每个响应带 `X-Request-Id`；JSON 日志记录模型、耗时、token、finish_reason、工具调用数、心跳数。
- SIGTERM 优雅退出：`/healthz` 先变 503，等待进行中的请求。
- 反向代理：关闭缓冲、读超时 > 300s，例如 Nginx `proxy_buffering off; proxy_read_timeout 360s;`。
  compose 默认只监听 127.0.0.1，建议放在 HTTPS 反向代理后面。

## 目录

```
cmd/corelink/          入口、优雅退出
internal/config/       环境变量配置与校验
internal/server/       路由、令牌校验、限流、对话/模型/状态接口、测试
internal/openai/       请求解析、校验、透传；响应结构
internal/anthropic/    OpenAI ⇄ Anthropic 转换（请求/响应/流）
internal/respond/      延迟提交响应头 + 心跳写入器
internal/upstream/     上游客户端、重试、空闲超时
internal/sse/          SSE 解析
internal/apierr/       统一错误格式
examples/client.py     调用示例
```
