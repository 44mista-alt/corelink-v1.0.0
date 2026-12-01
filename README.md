# corelink（TypeScript 版）

OpenAI 兼容的转发服务，纯 TypeScript，只用 Web 标准 API（`fetch`、`ReadableStream`、`crypto.subtle`），
**零运行时依赖**，可以直接放进 Lovable 项目，也可以单独部署成 Cloudflare Worker。

## 接口（标准 OpenAI 兼容）

| 方法 | 路径 | 说明 |
|---|---|---|
| POST | `/v1/chat/completions` | 对话，请求/响应与 OpenAI 一致 |
| GET | `/v1/models` | 模型列表（缓存 5 分钟，失败回退旧缓存） |
| GET | `/v1/status` | 需令牌，返回运行状态 |
| GET | `/healthz` | 免令牌，返回 `ok` |

```python
client = OpenAI(base_url="https://你的域名/v1", api_key=SVC_TOKEN)
```

## 方式一：放进 Lovable 项目

1. 把 `src/lib/relay/` 和 `src/routes/` 下的文件按相同路径放进项目（`src/routes/healthz.ts`、
   `src/routes/v1/chat/completions.ts`、`src/routes/v1/models.ts`、`src/routes/v1/status.ts`）。
2. 确认项目已开启 Lovable Cloud / AI（平台会自动注入 `LOVABLE_API_KEY`），然后在 Secrets 里**只添加 `SVC_TOKEN`**（你自己生成的长随机字符串）。
   上游默认就是平台自带的 AI 接口，不需要填 URL 或上游 key。
3. 重新构建。无需安装任何 npm 包；路由写法与项目原有的 `createFileRoute(...).server.handlers` 一致。

> `test/`、`worker/`、`tsconfig.json`、`package.json` 只用于独立测试/部署，不要拷进 Lovable 项目。

## 方式二：独立 Cloudflare Worker

```bash
npm i -D wrangler
npx wrangler secret put SVC_TOKEN --config worker/wrangler.toml
npx wrangler secret put UPSTREAM_KEY --config worker/wrangler.toml   # Worker 环境没有平台自动注入的 key，需要手动设置
npm run worker:deploy
```

## 功能

**参数传递**：未知字段（`response_format`、`seed`、`logprobs` …）原样透传；已知字段校验
（`temperature` 0–2、`top_p` 0–1、`max_tokens` 正整数、`stop` ≤4、`tools` ≤128、`tool_choice` 合法、
tool 消息必须有 `tool_call_id`），失败 400 并在 `error.details` 列出全部问题。
`max_completion_tokens` 视为 `max_tokens`；`developer` 等同 `system`。单条消息 100 万字符，最多 500 条。

**工具调用**：OpenAI 格式模型原样透传。`anthropic/*` 模型自动转换 tools / tool_choice（auto、required、
none、指定函数）/ parallel_tool_calls / tool_calls / tool 结果（连续多条合并为一轮）/ 图片 / stop；
工具调用 id 沿用上游，下一轮 `tool_call_id` 直接对得上。流式时先发一片 `tool_calls`（finish_reason 为 null），
再发一片只带 `finish_reason`；`stream_options.include_usage` 追加 usage；最后 `data: [DONE]`。

**超时与心跳**：

| 变量 | 默认 | 作用 |
|---|---|---|
| `NONSTREAM_TIMEOUT` | 300s | 非流式总时限（含重试），超时 504 |
| `STREAM_IDLE_TIMEOUT` | 300s | 流式期间上游最长静默 |
| `STREAM_MAX_DURATION` | 30m | 单个流式请求上限 |
| `HEARTBEAT_DELAY` | 10s | 上游这么久没响应就开始保活 |
| `HEARTBEAT_INTERVAL` | 15s | 每静默这么久发一次心跳 |

- 流式心跳：`: keepalive` 注释行，SSE 客户端自动忽略。
- 非流式心跳：在 JSON 前写 `\n`，`resp.json()` 照常解析。
- **为什么必须有**：Cloudflare 对 100 秒内没有任何响应的请求会直接返回 524。心跳让 300 秒的非流式请求也能跑完。
- 心跳开始后状态码已是 200（响应头 `X-Keepalive: 1`），之后的错误写在 body 的 `error` 字段，调用方需检查。

**其他**：网络错误与 408/409/429/5xx/529 自动重试（指数退避，遵守 `Retry-After`，只在尚未输出时重试）；
上游 401/403 转为 502 `upstream_auth_failed`；客户端断开立即取消上游；每个响应带 `X-Request-Id`；
JSON 日志记录模型、耗时、token、finish_reason、工具调用数、心跳数；令牌常量时间比较，少于 24 字符时拒绝服务。

## 本地测试

```bash
npm i
npm run typecheck
npm test        # 11 个用例：鉴权、校验、透传、Anthropic 转换、流式、心跳、超时、重试、模型缓存
```

## 目录

```
src/lib/relay/handler.server.ts        入口 handle(route, request, env)，对话/模型/状态
src/lib/relay/config.server.ts         环境变量
src/lib/relay/auth.server.ts           令牌校验、请求 id
src/lib/relay/openai.server.ts         请求解析、校验、透传；响应类型
src/lib/relay/anthropic.server.ts      OpenAI ⇄ Anthropic 转换（含流式）
src/lib/relay/lazy-response.server.ts  延迟提交响应 + 心跳
src/lib/relay/upstream.server.ts       上游请求、重试、SSE 解析、空闲超时
src/lib/relay/errors.server.ts         OpenAI 格式错误
src/routes/…                           Lovable（TanStack Start）路由
worker/                                独立 Worker 入口与 wrangler 配置
test/                                  测试
```
