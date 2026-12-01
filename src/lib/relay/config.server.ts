// Service configuration, read from environment variables (Lovable Secrets / Worker vars).

export type Env = Record<string, string | undefined>;

export interface Config {
  tokens: string[];
  tokenHeader: string;

  upstreamUrl: string;
  upstreamKey: string;

  anthropicMode: "messages" | "openai";
  anthropicUrl: string;
  anthropicKey: string;
  anthropicVersion: string;
  anthropicStripPrefix: boolean;

  defaultModel: string;
  defaultMaxTokens: number;
  staticModels: string[];

  nonStreamTimeoutMs: number;
  streamIdleTimeoutMs: number;
  streamMaxMs: number;
  heartbeatIntervalMs: number;
  heartbeatDelayMs: number;
  nonStreamHeartbeat: boolean;

  maxRetries: number;
  retryBaseMs: number;
  maxBodyBytes: number;
  modelsCacheTtlMs: number;

  logLevel: "debug" | "info" | "warn" | "error";

  /** Configuration problems; non-empty → requests get 500 "server not configured". */
  errors: string[];
}

export const MIN_TOKEN_LEN = 24;

// Platform defaults: the built-in AI endpoint and the key the platform injects automatically.
// Override with UPSTREAM_URL / UPSTREAM_KEY only if you want a different upstream.
const DEFAULT_UPSTREAM_URL = "https://ai.gateway.lovable.dev/v1";
const PLATFORM_KEY_ENV = "LOVABLE_API_KEY";

export function loadConfig(env: Env): Config {
  const errors: string[] = [];
  const str = (k: string, d = "") => (env[k] ?? "").trim() || d;
  const list = (k: string) => str(k).split(",").map((s) => s.trim()).filter(Boolean);
  const int = (k: string, d: number) => {
    const v = str(k);
    if (!v) return d;
    const n = Number(v);
    if (!Number.isInteger(n)) {
      errors.push(`${k}: invalid integer`);
      return d;
    }
    return n;
  };
  const bool = (k: string, d: boolean) => {
    const v = str(k).toLowerCase();
    if (!v) return d;
    if (["1", "true", "yes", "on"].includes(v)) return true;
    if (["0", "false", "no", "off"].includes(v)) return false;
    errors.push(`${k}: invalid boolean`);
    return d;
  };
  const dur = (k: string, d: number) => {
    const v = str(k);
    if (!v) return d;
    const ms = parseDuration(v);
    if (ms === undefined || ms <= 0) {
      errors.push(`${k}: invalid duration`);
      return d;
    }
    return ms;
  };

  // Only SVC_TOKEN is required; upstream URL and key default to the platform-provided ones.
  const upstreamUrl = str("UPSTREAM_URL", DEFAULT_UPSTREAM_URL).replace(/\/+$/, "");
  const upstreamKey = str("UPSTREAM_KEY") || str(PLATFORM_KEY_ENV);
  const mode = str("ANTHROPIC_MODE", "messages").toLowerCase();
  const level = str("LOG_LEVEL", "info").toLowerCase();

  const cfg: Config = {
    tokens: list("SVC_TOKEN"),
    tokenHeader: str("TOKEN_HEADER"),
    upstreamUrl,
    upstreamKey,
    anthropicMode: mode === "openai" ? "openai" : "messages",
    anthropicUrl: (str("ANTHROPIC_BASE_URL") || upstreamUrl).replace(/\/+$/, ""),
    anthropicKey: str("ANTHROPIC_API_KEY") || upstreamKey,
    anthropicVersion: str("ANTHROPIC_VERSION", "2023-06-01"),
    anthropicStripPrefix: bool("ANTHROPIC_STRIP_PREFIX", false),
    defaultModel: str("DEFAULT_MODEL", "openai/gpt-6-astra"),
    defaultMaxTokens: int("DEFAULT_MAX_TOKENS", 4096),
    staticModels: list("MODELS"),
    nonStreamTimeoutMs: dur("NONSTREAM_TIMEOUT", 300_000),
    streamIdleTimeoutMs: dur("STREAM_IDLE_TIMEOUT", 300_000),
    streamMaxMs: dur("STREAM_MAX_DURATION", 30 * 60_000),
    heartbeatIntervalMs: dur("HEARTBEAT_INTERVAL", 15_000),
    heartbeatDelayMs: dur("HEARTBEAT_DELAY", 10_000),
    nonStreamHeartbeat: bool("NONSTREAM_HEARTBEAT", true),
    maxRetries: int("UPSTREAM_MAX_RETRIES", 2),
    retryBaseMs: dur("UPSTREAM_RETRY_BASE_DELAY", 500),
    maxBodyBytes: int("MAX_BODY_BYTES", 20 * 1024 * 1024),
    modelsCacheTtlMs: dur("MODELS_CACHE_TTL", 5 * 60_000),
    logLevel: (["debug", "info", "warn", "error"].includes(level) ? level : "info") as Config["logLevel"],
    errors,
  };

  if (mode !== "messages" && mode !== "openai") errors.push("ANTHROPIC_MODE must be 'messages' or 'openai'");
  if (!cfg.tokens.length) errors.push("SVC_TOKEN is required");
  if (cfg.tokens.some((t) => t.length < MIN_TOKEN_LEN)) errors.push(`SVC_TOKEN: each token must be at least ${MIN_TOKEN_LEN} characters`);
  if (!cfg.upstreamUrl) errors.push("UPSTREAM_URL is required");
  else if (!/^https?:\/\//.test(cfg.upstreamUrl)) errors.push("UPSTREAM_URL must start with http:// or https://");
  if (!cfg.upstreamKey) errors.push("upstream key missing: enable Lovable Cloud/AI so LOVABLE_API_KEY is injected, or set UPSTREAM_KEY");
  if (cfg.tokenHeader && !/^[A-Za-z0-9-]{1,64}$/.test(cfg.tokenHeader)) errors.push("TOKEN_HEADER: invalid header name");
  if (cfg.defaultMaxTokens <= 0) errors.push("DEFAULT_MAX_TOKENS must be > 0");
  if (cfg.maxRetries < 0 || cfg.maxRetries > 10) errors.push("UPSTREAM_MAX_RETRIES must be between 0 and 10");
  return cfg;
}

/** "300" (seconds), "500ms", "15s", "5m", "1h", "1m30s". */
export function parseDuration(v: string): number | undefined {
  if (/^\d+(\.\d+)?$/.test(v)) return Number(v) * 1000;
  const unit: Record<string, number> = { ms: 1, s: 1000, m: 60_000, h: 3_600_000 };
  let total = 0;
  let consumed = 0;
  for (const m of v.matchAll(/(\d+(?:\.\d+)?)(ms|s|m|h)/g)) {
    total += Number(m[1]) * unit[m[2]];
    consumed += m[0].length;
  }
  return consumed === v.length && consumed > 0 ? total : undefined;
}
