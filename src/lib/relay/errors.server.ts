// OpenAI-shaped errors.

export type ErrorType = "invalid_request_error" | "authentication_error" | "rate_limit_error" | "server_error" | "upstream_error";

function typeFor(status: number): ErrorType {
  if (status === 401) return "authentication_error";
  if (status === 429) return "rate_limit_error";
  if (status >= 500) return "server_error";
  return "invalid_request_error";
}

export class ApiError extends Error {
  readonly type: ErrorType;
  readonly details?: unknown;
  constructor(
    readonly status: number,
    readonly code: string,
    message: string,
    opts: { type?: ErrorType; details?: unknown; cause?: unknown } = {},
  ) {
    super(message, { cause: opts.cause });
    this.type = opts.type ?? typeFor(status);
    this.details = opts.details;
  }

  body(): string {
    return JSON.stringify({
      error: { message: this.message, type: this.type, code: this.code, ...(this.details !== undefined ? { details: this.details } : {}) },
    });
  }
}

export function errorResponse(e: ApiError, headers: HeadersInit = {}): Response {
  const h = new Headers(headers);
  h.set("Content-Type", "application/json; charset=utf-8");
  h.set("Cache-Control", "no-store");
  if (e.status === 401) h.set("WWW-Authenticate", "Bearer");
  if (e.status === 429 && !h.has("Retry-After")) h.set("Retry-After", "1");
  return new Response(e.body(), { status: e.status, headers: h });
}

/** Upstream non-2xx → ApiError. Upstream auth failures become 502 so callers don't think their own key is wrong. */
export function fromUpstream(status: number, text: string): ApiError {
  let message = "";
  let code = "";
  try {
    const j = JSON.parse(text) as { error?: unknown; message?: unknown };
    if (j && typeof j.error === "object" && j.error) {
      const e = j.error as { message?: unknown; code?: unknown; type?: unknown };
      if (typeof e.message === "string") message = e.message;
      if (typeof e.code === "string" || typeof e.code === "number") code = String(e.code);
      if (!code && typeof e.type === "string") code = e.type;
    } else if (typeof j?.error === "string") message = j.error;
    if (!message && typeof j?.message === "string") message = j.message;
  } catch {
    /* not JSON */
  }
  if (!message) message = text.trim().slice(0, 512) || `upstream returned ${status}`;
  if (!code) code = `upstream_${status}`;

  let out = status;
  if (status === 401 || status === 403) {
    out = 502;
    code = "upstream_auth_failed";
  } else if (status === 529) out = 503;
  else if (status < 400 || status > 599) out = 502;
  return new ApiError(out, code, message, { type: "upstream_error" });
}
