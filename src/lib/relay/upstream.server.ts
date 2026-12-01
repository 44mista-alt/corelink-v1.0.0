// Upstream HTTP client: retries (before any response is consumed), abort-aware sleep, SSE parsing.
import { ApiError, fromUpstream } from "./errors.server";

export interface RetryOpts {
  maxRetries: number;
  baseMs: number;
  signal: AbortSignal;
  log?: (msg: string, data: Record<string, unknown>) => void;
}

const RETRYABLE = new Set([408, 409, 429, 500, 502, 503, 504, 529]);

export function sleep(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal.aborted) return reject(signal.reason);
    const t = setTimeout(() => {
      signal.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    const onAbort = () => {
      clearTimeout(t);
      reject(signal.reason);
    };
    signal.addEventListener("abort", onAbort, { once: true });
  });
}

function retryAfterMs(v: string | null): number {
  if (!v) return 0;
  const n = Number(v);
  if (Number.isFinite(n)) return n * 1000;
  const t = Date.parse(v);
  return Number.isFinite(t) ? Math.max(0, t - Date.now()) : 0;
}

/** POST JSON; returns a 2xx Response or throws ApiError. Retries network errors and retryable statuses. */
export async function postJSON(url: string, headers: Record<string, string>, body: unknown, o: RetryOpts): Promise<Response> {
  const payload = JSON.stringify(body);
  for (let attempt = 0; ; attempt++) {
    let err: ApiError;
    let wait = 0;
    let res: Response | undefined;
    try {
      res = await fetch(url, { method: "POST", headers: { "Content-Type": "application/json", ...headers }, body: payload, signal: o.signal });
    } catch (e) {
      if (o.signal.aborted) throw o.signal.reason ?? e;
      res = undefined;
      err = new ApiError(502, "upstream_unreachable", "upstream unreachable", { cause: e });
    }
    if (res) {
      if (res.ok) return res;
      const text = await res.text().catch(() => "");
      err = fromUpstream(res.status, text);
      if (!RETRYABLE.has(res.status)) throw err;
      wait = retryAfterMs(res.headers.get("retry-after"));
    }
    if (attempt >= o.maxRetries) throw err!;
    let delay = o.baseMs * 2 ** attempt;
    delay += Math.random() * (delay / 2);
    delay = Math.min(Math.max(delay, wait), 20_000);
    o.log?.("upstream retry", { attempt: attempt + 1, delay_ms: Math.round(delay), err: err!.message });
    await sleep(delay, o.signal);
  }
}

export interface SSEEvent {
  event?: string;
  data: string;
}

/**
 * Iterates SSE events from a byte stream. Comment lines (": ...") are skipped.
 * Each read waits at most idleMs; on expiry onIdle() is called and the iterator throws IdleTimeout.
 */
export class IdleTimeout extends Error {
  constructor(readonly ms: number) {
    super(`upstream sent no data for ${ms}ms`);
  }
}

export async function* readSSE(body: ReadableStream<Uint8Array>, idleMs: number, onIdle: () => void): AsyncGenerator<SSEEvent> {
  const reader = body.getReader();
  const dec = new TextDecoder();
  let buf = "";
  let event: string | undefined;
  let data: string[] = [];
  try {
    for (;;) {
      let timer: ReturnType<typeof setTimeout> | undefined;
      const idle = new Promise<never>((_, reject) => {
        timer = setTimeout(() => {
          onIdle();
          reject(new IdleTimeout(idleMs));
        }, idleMs);
      });
      let r: ReadableStreamReadResult<Uint8Array>;
      try {
        r = await Promise.race([reader.read(), idle]);
      } finally {
        clearTimeout(timer);
      }
      if (r.done) break;
      buf += dec.decode(r.value, { stream: true });
      let nl: number;
      while ((nl = buf.indexOf("\n")) >= 0) {
        const line = buf.slice(0, nl).replace(/\r$/, "");
        buf = buf.slice(nl + 1);
        if (line === "") {
          if (data.length) yield { event, data: data.join("\n") };
          event = undefined;
          data = [];
          continue;
        }
        if (line.startsWith(":")) continue;
        const i = line.indexOf(":");
        const field = i < 0 ? line : line.slice(0, i);
        const value = i < 0 ? "" : line.slice(i + 1).replace(/^ /, "");
        if (field === "event") event = value;
        else if (field === "data") data.push(value);
      }
    }
    buf += dec.decode();
    if (buf.startsWith("data:")) data.push(buf.slice(5).replace(/^ /, "").replace(/\r?\n?$/, ""));
    if (data.length) yield { event, data: data.join("\n") };
  } finally {
    reader.releaseLock();
    body.cancel().catch(() => {});
  }
}

/** GET with timeout; returns text or throws ApiError. */
export async function getText(url: string, headers: Record<string, string>, timeoutMs: number): Promise<string> {
  const ac = new AbortController();
  const t = setTimeout(() => ac.abort(), timeoutMs);
  try {
    const res = await fetch(url, { headers, signal: ac.signal });
    const text = await res.text();
    if (!res.ok) throw fromUpstream(res.status, text);
    return text;
  } catch (e) {
    if (e instanceof ApiError) throw e;
    throw new ApiError(502, "upstream_unreachable", "upstream unreachable", { cause: e });
  } finally {
    clearTimeout(t);
  }
}
