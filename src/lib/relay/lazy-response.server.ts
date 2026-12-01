// Response writer with lazy commit + keepalive heartbeats.
//
// The Response is not created until there is something to send. If the upstream is slow, after
// heartbeatDelay we commit a 200 streaming response and write keepalive bytes on every interval of
// silence, so proxies with idle timeouts (Cloudflare ~100s, Nginx 60s) don't cut the connection:
//   - stream mode: SSE comment ": keepalive\n\n" (ignored by SSE clients)
//   - json mode:   "\n" before the JSON body (leading whitespace is valid JSON)
// Errors before commit get a real HTTP status; after commit they are written in-band.
import { ApiError, errorResponse } from "./errors.server";

export type Mode = "json" | "stream";

export class ClientGone extends Error {
  constructor() {
    super("client disconnected");
  }
}

const enc = new TextEncoder();

export class LazyResponse {
  readonly response: Promise<Response>;
  heartbeats = 0;

  private resolve!: (r: Response) => void;
  private committed = false;
  private broken = false;
  private closed = false;
  private lastWrite = Date.now();
  private pending = 0;
  private chain: Promise<void> = Promise.resolve();
  private readonly writer: WritableStreamDefaultWriter<Uint8Array>;
  private readonly readable: ReadableStream<Uint8Array>;
  private delayTimer?: ReturnType<typeof setTimeout>;
  private beatTimer?: ReturnType<typeof setInterval>;

  constructor(
    private readonly mode: Mode,
    private readonly headers: Record<string, string>,
    private readonly onClientGone: () => void,
  ) {
    this.response = new Promise((r) => (this.resolve = r));
    const ts = new TransformStream<Uint8Array, Uint8Array>();
    this.readable = ts.readable;
    this.writer = ts.writable.getWriter();
    this.writer.closed.catch(() => this.markBroken());
  }

  private markBroken() {
    if (this.broken) return;
    this.broken = true;
    this.stopHeartbeat();
    this.onClientGone();
  }

  private streamHeaders(early: boolean): Headers {
    const h = new Headers(this.headers);
    if (this.mode === "stream") {
      h.set("Content-Type", "text/event-stream; charset=utf-8");
      h.set("Cache-Control", "no-cache, no-transform");
    } else {
      h.set("Content-Type", "application/json; charset=utf-8");
      h.set("Cache-Control", "no-store");
    }
    h.set("X-Accel-Buffering", "no");
    if (early) h.set("X-Keepalive", "1");
    return h;
  }

  private commit(early = false) {
    if (this.committed) return;
    this.committed = true;
    this.resolve(new Response(this.readable, { status: 200, headers: this.streamHeaders(early) }));
  }

  get isCommitted() {
    return this.committed;
  }

  private enqueue(bytes: Uint8Array): Promise<void> {
    this.pending++;
    this.chain = this.chain.then(async () => {
      try {
        if (this.broken) throw new ClientGone();
        await this.writer.write(bytes);
        this.lastWrite = Date.now();
      } catch {
        this.markBroken();
        throw new ClientGone();
      } finally {
        this.pending--;
      }
    });
    return this.chain;
  }

  /** Commit (if needed) and write. Rejects with ClientGone if the client disconnected. */
  write(s: string): Promise<void> {
    this.commit();
    return this.enqueue(enc.encode(s));
  }

  /** Complete JSON body. Before commit → normal response with given status. */
  async final(status: number, body: string): Promise<void> {
    this.stopHeartbeat();
    if (!this.committed) {
      this.committed = true;
      const h = this.streamHeaders(false);
      h.delete("X-Accel-Buffering");
      this.resolve(new Response(body, { status, headers: h }));
      return;
    }
    await this.enqueue(enc.encode(body));
    await this.close();
  }

  /** Error: real status before commit, in-band after. */
  async error(e: ApiError): Promise<void> {
    this.stopHeartbeat();
    if (!this.committed) {
      this.committed = true;
      this.resolve(errorResponse(e, { ...this.headers, "X-Error-Code": e.code }));
      return;
    }
    try {
      if (this.mode === "stream") {
        await this.enqueue(enc.encode(`data: ${e.body()}\n\ndata: [DONE]\n\n`));
      } else {
        await this.enqueue(enc.encode(e.body()));
      }
    } catch {
      /* client gone */
    }
    await this.close();
  }

  async close(): Promise<void> {
    this.stopHeartbeat();
    if (this.closed) return;
    this.closed = true;
    try {
      await this.chain;
    } catch {
      /* ignore */
    }
    await this.writer.close().catch(() => {});
  }

  startHeartbeat(delayMs: number, intervalMs: number) {
    if (intervalMs <= 0) return;
    const beat = () => {
      if (this.broken || this.closed || this.pending > 0) return;
      if (Date.now() - this.lastWrite < intervalMs) return;
      this.heartbeats++;
      this.enqueue(enc.encode(this.mode === "stream" ? ": keepalive\n\n" : "\n")).catch(() => {});
    };
    this.delayTimer = setTimeout(() => {
      if (!this.committed) {
        this.commit(true);
        this.lastWrite = 0; // force an immediate first beat
        beat();
      }
      this.beatTimer = setInterval(beat, Math.max(250, Math.floor(intervalMs / 3)));
    }, Math.max(0, delayMs));
  }

  stopHeartbeat() {
    clearTimeout(this.delayTimer);
    clearInterval(this.beatTimer);
  }
}
