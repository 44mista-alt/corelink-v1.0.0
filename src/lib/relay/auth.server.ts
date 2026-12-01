import type { Config } from "./config.server";

const enc = new TextEncoder();

async function sha256(s: string): Promise<Uint8Array> {
  return new Uint8Array(await crypto.subtle.digest("SHA-256", enc.encode(s)));
}

function equal(a: Uint8Array, b: Uint8Array): boolean {
  let d = a.length ^ b.length;
  for (let i = 0; i < a.length && i < b.length; i++) d |= a[i] ^ b[i];
  return d === 0;
}

/** Caller token: TOKEN_HEADER (if configured) or Authorization: Bearer. */
export function readToken(request: Request, cfg: Config): string {
  if (cfg.tokenHeader) {
    const v = request.headers.get(cfg.tokenHeader)?.trim();
    if (v) return v;
  }
  const m = /^bearer\s+(.+)$/i.exec((request.headers.get("authorization") ?? "").trim());
  return m ? m[1].trim() : "";
}

/** Constant-time comparison against every configured token (no early exit). */
export async function checkToken(request: Request, cfg: Config): Promise<boolean> {
  const got = readToken(request, cfg);
  if (!got) return false;
  const g = await sha256(got);
  let ok = false;
  for (const t of cfg.tokens) {
    if (equal(g, await sha256(t))) ok = true;
  }
  return ok;
}

export function requestId(request: Request): string {
  const v = request.headers.get("x-request-id");
  return v && /^[\w.-]{1,128}$/.test(v) ? v : crypto.randomUUID().replace(/-/g, "");
}
