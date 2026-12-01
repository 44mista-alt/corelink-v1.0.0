// Framework-agnostic request handling: handle(request, env) → Response.
// Used by the TanStack Start routes (Lovable) and by the standalone Worker entry.
import { convertRequest, convertResponse, StreamConverter, UpstreamStreamError, type AStreamEvent } from "./anthropic.server";
import { checkToken, requestId } from "./auth.server";
import { loadConfig, type Config, type Env } from "./config.server";
import { ApiError, errorResponse } from "./errors.server";
import { ClientGone, LazyResponse } from "./lazy-response.server";
import { parseChatRequest, upstreamBody, ValidationError, type ChatRequest } from "./openai.server";
import { getText, IdleTimeout, postJSON, readSSE } from "./upstream.server";

// ---------------------------------------------------------------------------
// logging
// ---------------------------------------------------------------------------
const LEVELS = { debug: 10, info: 20, warn: 30, error: 40 } as const;
function logger(cfg: Config) {
  const min = LEVELS[cfg.logLevel];
  const emit = (level: keyof typeof LEVELS, msg: string, data: Record<string, unknown> = {}) => {
    if (LEVELS[level] < min) return;
    const line = JSON.stringify({ time: new Date().toISOString(), level, msg, ...data });
    (level === "error" ? console.error : level === "warn" ? console.warn : console.log)(line);
  };
  return {
    debug: (m: string, d?: Record<string, unknown>) => emit("debug", m, d),
    info: (m: string, d?: Record<string, unknown>) => emit("info", m, d),
    warn: (m: string, d?: Record<string, unknown>) => emit("warn", m, d),
    error: (m: string, d?: Record<string, unknown>) => emit("error", m, d),
  };
}
type Log = ReturnType<typeof logger>;

// Config is parsed once per env object (Workers reuse isolates).
let cached: { env: Env; snapshot: string; cfg: Config } | undefined;
function getConfig(env: Env): Config {
  const snapshot = JSON.stringify(env);
  if (!cached || cached.snapshot !== snapshot) cached = { env, snapshot, cfg: loadConfig(env) };
  return cached.cfg;
}

/** Default env source: process.env when available (Node / nodejs_compat). */
export function defaultEnv(): Env {
  const p = (globalThis as { process?: { env?: Env } }).process;
  return p?.env ?? {};
}

// ---------------------------------------------------------------------------
// entry
// ---------------------------------------------------------------------------
export type Route = "chat" | "models" | "status";

export async function handle(route: Route, request: Request, env: Env = defaultEnv()): Promise<Response> {
  const rid = requestId(request);
  const base = { "X-Request-Id": rid };
  const cfg = getConfig(env);
  const log = logger(cfg);

  if (cfg.errors.length) {
    log.error("configuration invalid", { rid, errors: cfg.errors });
    return errorResponse(new ApiError(500, "not_configured", "server not configured"), base);
  }
  if (!(await checkToken(request, cfg))) {
    log.debug("auth rejected", { rid, path: new URL(request.url).pathname });
    return errorResponse(new ApiError(401, "invalid_api_key", "Incorrect API key provided"), base);
  }

  try {
    switch (route) {
      case "chat":
        return await chat(request, cfg, log, rid);
      case "models":
        return await models(cfg, log, rid);
      case "status":
        return status(cfg, rid);
    }
  } catch (e) {
    const err = e instanceof ApiError ? e : new ApiError(500, "internal_error", "Internal error");
    if (!(e instanceof ApiError)) log.error("unhandled", { rid, err: String(e) });
    return errorResponse(err, base);
  }
}

/** Unauthenticated liveness probe. */
export function healthz(): Response {
  return new Response("ok", { headers: { "Cache-Control": "no-store", "Content-Type": "text/plain" } });
}

// ---------------------------------------------------------------------------
// chat
// ---------------------------------------------------------------------------
interface Result {
  inputTokens: number;
  outputTokens: number;
  finish: string;
  toolCalls: number;
}

async function readBody(request: Request, cfg: Config): Promise<unknown> {
  const len = Number(request.headers.get("content-length") ?? 0);
  if (len > cfg.maxBodyBytes) throw new ApiError(413, "body_too_large", "request body too large");
  const text = await request.text().catch(() => {
    throw new ApiError(400, "body_read_failed", "could not read request body");
  });
  if (text.length > cfg.maxBodyBytes) throw new ApiError(413, "body_too_large", "request body too large");
  try {
    return JSON.parse(text);
  } catch {
    throw new ApiError(400, "invalid_json", "body must be valid JSON");
  }
}

async function chat(request: Request, cfg: Config, log: Log, rid: string): Promise<Response> {
  const body = await readBody(request, cfg);
  let req: ChatRequest;
  try {
    req = parseChatRequest(body, cfg.defaultModel);
  } catch (e) {
    if (e instanceof ValidationError) throw new ApiError(400, "invalid_body", "invalid request", { details: e.issues });
    throw e;
  }

  const anthropic = req.model.startsWith("anthropic/") && cfg.anthropicMode === "messages";

  // Upstream is aborted on: overall timeout, stream idle timeout, or client disconnect.
  const ac = new AbortController();
  const limitMs = req.stream ? cfg.streamMaxMs : cfg.nonStreamTimeoutMs;
  let reason: "timeout" | "idle" | "client" | undefined;
  const abort = (r: typeof reason) => {
    if (!reason) reason = r;
    ac.abort(new Error(r));
  };
  const timer = setTimeout(() => abort("timeout"), limitMs);
  request.signal?.addEventListener?.("abort", () => abort("client"), { once: true });

  const out = new LazyResponse(req.stream ? "stream" : "json", { "X-Request-Id": rid }, () => abort("client"));
  if (req.stream || cfg.nonStreamHeartbeat) out.startHeartbeat(cfg.heartbeatDelayMs, cfg.heartbeatIntervalMs);

  const started = Date.now();
  const ctx: Ctx = { cfg, log, rid, req, out, signal: ac.signal, onIdle: () => abort("idle") };
  const run = anthropic ? (req.stream ? anthropicStream : anthropicOnce) : req.stream ? openaiStream : openaiOnce;

  // Runs in the background; the Response is returned as soon as it is committed.
  const done = run(ctx)
    .then((res) => {
      log.info("chat", { ...meta(), ...res });
    })
    .catch(async (e) => {
      if (e instanceof ClientGone || reason === "client") {
        log.info("chat client disconnected", meta());
        return;
      }
      const err = toApiError(e, reason, req.stream, cfg);
      log.warn("chat failed", { ...meta(), status: err.status, code: err.code, err: String((e as Error)?.message ?? e) });
      await out.error(err);
    })
    .finally(() => {
      clearTimeout(timer);
      out.stopHeartbeat();
    });

  function meta() {
    return { rid, model: req.model, stream: req.stream, ms: Date.now() - started, messages: req.messages.length, tools: req.tools?.length ?? 0, heartbeats: out.heartbeats };
  }

  void done;
  return out.response;
}

function toApiError(e: unknown, reason: string | undefined, stream: boolean, cfg: Config): ApiError {
  if (e instanceof ApiError) return e;
  if (e instanceof IdleTimeout || reason === "idle")
    return new ApiError(504, "upstream_idle_timeout", `upstream sent no data for ${cfg.streamIdleTimeoutMs / 1000}s`);
  if (reason === "timeout") {
    const s = (stream ? cfg.streamMaxMs : cfg.nonStreamTimeoutMs) / 1000;
    return new ApiError(504, "upstream_timeout", `upstream did not finish within ${s}s`);
  }
  if (e instanceof UpstreamStreamError) return new ApiError(502, e.code, e.message, { type: "upstream_error" });
  return new ApiError(502, "upstream_error", "upstream request failed");
}

interface Ctx {
  cfg: Config;
  log: Log;
  rid: string;
  req: ChatRequest;
  out: LazyResponse;
  signal: AbortSignal;
  onIdle: () => void;
}

const retry = (c: Ctx) => ({
  maxRetries: c.cfg.maxRetries,
  baseMs: c.cfg.retryBaseMs,
  signal: c.signal,
  log: (m: string, d: Record<string, unknown>) => c.log.warn(m, { rid: c.rid, ...d }),
});

// ---- OpenAI-compatible upstream: passthrough ----

function openaiCall(c: Ctx) {
  const headers: Record<string, string> = { Authorization: `Bearer ${c.cfg.upstreamKey}` };
  if (c.req.stream) headers.Accept = "text/event-stream";
  return postJSON(`${c.cfg.upstreamUrl}/chat/completions`, headers, upstreamBody(c.req), retry(c));
}

async function openaiOnce(c: Ctx): Promise<Result> {
  const res = await openaiCall(c);
  const text = await res.text();
  const r: Result = { inputTokens: 0, outputTokens: 0, finish: "", toolCalls: 0 };
  try {
    const j = JSON.parse(text);
    r.inputTokens = j?.usage?.prompt_tokens ?? 0;
    r.outputTokens = j?.usage?.completion_tokens ?? 0;
    r.finish = j?.choices?.[0]?.finish_reason ?? "";
    r.toolCalls = j?.choices?.[0]?.message?.tool_calls?.length ?? 0;
  } catch {
    throw new ApiError(502, "upstream_bad_response", "could not decode upstream response");
  }
  await c.out.final(200, text);
  return r;
}

async function openaiStream(c: Ctx): Promise<Result> {
  const res = await openaiCall(c);
  const r: Result = { inputTokens: 0, outputTokens: 0, finish: "", toolCalls: 0 };
  if (!res.body) throw new ApiError(502, "upstream_bad_response", "empty upstream stream");
  for await (const ev of readSSE(res.body, c.cfg.streamIdleTimeoutMs, c.onIdle)) {
    const data = ev.data.trim();
    if (data === "[DONE]") break;
    inspect(data, r);
    await c.out.write(`data: ${data}\n\n`);
  }
  await c.out.write("data: [DONE]\n\n");
  await c.out.close();
  return r;
}

function inspect(data: string, r: Result) {
  if (!data.includes('"finish_reason":"') && !data.includes('"usage":{') && !data.includes('"tool_calls"')) return;
  try {
    const j = JSON.parse(data);
    for (const ch of j?.choices ?? []) {
      for (const tc of ch?.delta?.tool_calls ?? []) if (tc?.id) r.toolCalls++;
      if (ch?.finish_reason) r.finish = ch.finish_reason;
    }
    if (j?.usage) {
      r.inputTokens = j.usage.prompt_tokens ?? 0;
      r.outputTokens = j.usage.completion_tokens ?? 0;
    }
  } catch {
    /* ignore */
  }
}

// ---- Anthropic Messages upstream: converted ----

function anthropicCall(c: Ctx) {
  const model = c.cfg.anthropicStripPrefix ? c.req.model.replace(/^anthropic\//, "") : c.req.model;
  const headers: Record<string, string> = {
    Authorization: `Bearer ${c.cfg.anthropicKey}`,
    "x-api-key": c.cfg.anthropicKey,
    "anthropic-version": c.cfg.anthropicVersion,
  };
  if (c.req.stream) headers.Accept = "text/event-stream";
  return postJSON(`${c.cfg.anthropicUrl}/messages`, headers, convertRequest(c.req, model, c.cfg.defaultMaxTokens), retry(c));
}

async function anthropicOnce(c: Ctx): Promise<Result> {
  const res = await anthropicCall(c);
  let j: unknown;
  try {
    j = await res.json();
  } catch {
    if (c.signal.aborted) throw c.signal.reason;
    throw new ApiError(502, "upstream_bad_response", "could not decode upstream response");
  }
  const out = convertResponse(c.req.model, j as Parameters<typeof convertResponse>[1]);
  await c.out.final(200, JSON.stringify(out));
  return {
    inputTokens: out.usage.prompt_tokens,
    outputTokens: out.usage.completion_tokens,
    finish: out.choices[0].finish_reason,
    toolCalls: out.choices[0].message.tool_calls?.length ?? 0,
  };
}

async function anthropicStream(c: Ctx): Promise<Result> {
  const res = await anthropicCall(c);
  if (!res.body) throw new ApiError(502, "upstream_bad_response", "empty upstream stream");
  const conv = new StreamConverter(c.req.model, c.req.includeUsage);
  const emit = async (chunks: unknown[]) => {
    for (const ch of chunks) await c.out.write(`data: ${JSON.stringify(ch)}\n\n`);
  };
  for await (const ev of readSSE(res.body, c.cfg.streamIdleTimeoutMs, c.onIdle)) {
    let se: AStreamEvent;
    try {
      se = JSON.parse(ev.data);
    } catch {
      continue;
    }
    if (!se.type && ev.event) se.type = ev.event;
    await emit(conv.handle(se));
    if (se.type === "message_stop") break;
  }
  await emit(conv.finishChunks());
  await c.out.write("data: [DONE]\n\n");
  await c.out.close();
  return { inputTokens: conv.inputTokens, outputTokens: conv.outputTokens, finish: conv.finish, toolCalls: conv.toolCalls };
}

// ---------------------------------------------------------------------------
// models / status
// ---------------------------------------------------------------------------
let modelsCache: { at: number; body: string } | undefined;

async function models(cfg: Config, log: Log, rid: string): Promise<Response> {
  const h = { "Content-Type": "application/json; charset=utf-8", "X-Request-Id": rid };
  if (cfg.staticModels.length) {
    const data = cfg.staticModels.map((id) => ({ id, object: "model", created: 0, owned_by: "system" }));
    return new Response(JSON.stringify({ object: "list", data }), { headers: h });
  }
  if (modelsCache && Date.now() - modelsCache.at < cfg.modelsCacheTtlMs) {
    return new Response(modelsCache.body, { headers: { ...h, "Cache-Control": "private, max-age=60" } });
  }
  try {
    const body = await getText(`${cfg.upstreamUrl}/models`, { Authorization: `Bearer ${cfg.upstreamKey}` }, 15_000);
    modelsCache = { at: Date.now(), body };
    return new Response(body, { headers: { ...h, "Cache-Control": "private, max-age=60" } });
  } catch (e) {
    log.warn("models upstream failed", { rid, err: String((e as Error)?.message ?? e) });
    if (modelsCache) return new Response(modelsCache.body, { headers: { ...h, "Cache-Control": "no-store", "X-Cache": "stale" } });
    throw new ApiError(502, "upstream_error", "could not load models");
  }
}

function status(cfg: Config, rid: string): Response {
  return new Response(
    JSON.stringify({
      status: "ok",
      time: new Date().toISOString(),
      timeouts_s: {
        non_stream: cfg.nonStreamTimeoutMs / 1000,
        stream_idle: cfg.streamIdleTimeoutMs / 1000,
        stream_max: cfg.streamMaxMs / 1000,
        heartbeat_interval: cfg.heartbeatIntervalMs / 1000,
      },
    }),
    { headers: { "Content-Type": "application/json; charset=utf-8", "Cache-Control": "no-store", "X-Request-Id": rid } },
  );
}
