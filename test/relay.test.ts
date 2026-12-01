// Run: npx tsx --test test/relay.test.ts   (Node >= 20)
import { test, before, after } from "node:test";
import assert from "node:assert/strict";
import http from "node:http";
import type { AddressInfo } from "node:net";
import { handle } from "../src/lib/relay/handler.server";

const TOK = "tok-abcdefghijklmnopqrstuvwxyz0123";
type H = (req: http.IncomingMessage, res: http.ServerResponse, body: any) => unknown;
let handler: H = () => {};
let last: { path?: string; body?: any; headers?: http.IncomingHttpHeaders } = {};
let upstream: http.Server;
let base = "";

before(async () => {
  upstream = http.createServer(async (req, res) => {
    let raw = "";
    for await (const c of req) raw += c;
    const body = raw ? JSON.parse(raw) : undefined;
    last = { path: req.url, body, headers: req.headers };
    await handler(req, res, body);
  });
  await new Promise<void>((r) => upstream.listen(0, "127.0.0.1", r));
  base = `http://127.0.0.1:${(upstream.address() as AddressInfo).port}`;
});
after(() => upstream.close());

const env = (o: Record<string, string> = {}) => ({
  SVC_TOKEN: TOK, UPSTREAM_URL: base, UPSTREAM_KEY: "k", UPSTREAM_RETRY_BASE_DELAY: "10ms", LOG_LEVEL: "error", ...o,
});
const chat = (body: unknown, e = env(), token = TOK) =>
  handle("chat", new Request("http://x/v1/chat/completions", { method: "POST", headers: { Authorization: `Bearer ${token}` }, body: typeof body === "string" ? body : JSON.stringify(body) }), e);
const sse = (text: string) => {
  const lines = text.split("\n");
  return { data: lines.filter((l) => l.startsWith("data: ")).map((l) => l.slice(6)), comments: lines.filter((l) => l.startsWith(":")).length };
};

test("only SVC_TOKEN needed: platform key + default URL", async () => {
  const { loadConfig } = await import("../src/lib/relay/config.server");
  const c = loadConfig({ SVC_TOKEN: TOK, LOVABLE_API_KEY: "pk" });
  assert.deepEqual(c.errors, []);
  assert.equal(c.upstreamKey, "pk");
  assert.equal(c.upstreamUrl, "https://ai.gateway.lovable.dev/v1");
  assert.equal(loadConfig({ SVC_TOKEN: TOK }).errors.length, 1);
});

test("auth: 401 OpenAI-shaped; config missing → 500", async () => {
  const r = await chat({}, env(), "wrong-token-0123456789abcdef");
  assert.equal(r.status, 401);
  assert.equal((await r.json()).error.code, "invalid_api_key");
  const r2 = await chat({}, { SVC_TOKEN: TOK } as any);
  assert.equal(r2.status, 500);
});

test("validation errors → 400 with details", async () => {
  for (const b of ["nope", { messages: [{ role: "tool", content: "x" }] }, { messages: [{ role: "user", content: "x" }], temperature: 3 },
    { messages: [{ role: "user", content: "x" }], tool_choice: "bogus" }, { messages: [] }]) {
    const r = await chat(b);
    assert.equal(r.status, 400, JSON.stringify(b));
  }
});

test("openai passthrough: unknown params, tools, alias folded", async () => {
  handler = (_q, res) => res.end(JSON.stringify({ id: "x", choices: [{ index: 0, message: { role: "assistant", content: null, tool_calls: [{ id: "c1", type: "function", function: { name: "f", arguments: "{}" } }] }, finish_reason: "tool_calls" }] }));
  const r = await chat({ messages: [{ role: "user", content: "hi" }], max_completion_tokens: 10, seed: 7, response_format: { type: "json_object" },
    tools: [{ type: "function", function: { name: "f", parameters: { type: "object" } } }], tool_choice: "required" });
  assert.equal(r.status, 200);
  assert.equal((await r.json()).choices[0].finish_reason, "tool_calls");
  assert.equal(last.path, "/chat/completions");
  assert.equal(last.headers?.authorization, "Bearer k");
  const q = last.body;
  assert.equal(q.model, "openai/gpt-6-astra");
  assert.equal(q.max_tokens, 10);
  assert.equal(q.max_completion_tokens, undefined);
  assert.equal(q.seed, 7);
  assert.equal(q.tool_choice, "required");
  assert.ok(q.response_format && q.tools);
  assert.ok(r.headers.get("x-request-id"));
});

test("anthropic non-stream: tools, merged tool results, images, params", async () => {
  handler = (_q, res) => res.end(JSON.stringify({ id: "msg_1", content: [{ type: "text", text: "ok" }, { type: "tool_use", id: "toolu_9", name: "get_weather", input: { city: "HK" } }], stop_reason: "tool_use", usage: { input_tokens: 5, output_tokens: 6 } }));
  const r = await chat({
    model: "anthropic/claude-x",
    messages: [
      { role: "system", content: "S" }, { role: "user", content: "hi" },
      { role: "assistant", content: null, tool_calls: [{ id: "a", type: "function", function: { name: "f", arguments: '{"x":1}' } }, { id: "b", type: "function", function: { name: "g", arguments: "" } }] },
      { role: "tool", tool_call_id: "a", content: "1" }, { role: "tool", tool_call_id: "b", content: "2" },
      { role: "user", content: [{ type: "image_url", image_url: { url: "data:image/png;base64,AAA" } }] },
    ],
    tools: [{ type: "function", function: { name: "f" } }], tool_choice: "none", stop: "END", parallel_tool_calls: false, temperature: 1.5,
  });
  const j = await r.json();
  assert.equal(r.status, 200);
  assert.equal(j.choices[0].finish_reason, "tool_calls");
  assert.equal(j.choices[0].message.tool_calls[0].id, "toolu_9");
  assert.equal(j.choices[0].message.tool_calls[0].function.arguments, '{"city":"HK"}');
  assert.equal(j.usage.total_tokens, 11);
  const q = last.body;
  assert.equal(last.path, "/messages");
  assert.equal(q.system, "S");
  assert.equal(q.messages.length, 3);
  const lastTurn = q.messages[2].content;
  assert.equal(lastTurn.length, 3);
  assert.equal(lastTurn[0].type, "tool_result");
  assert.equal(lastTurn[2].type, "image");
  assert.deepEqual(q.tool_choice, { type: "none" });
  assert.deepEqual(q.stop_sequences, ["END"]);
  assert.equal(q.temperature, 1);
  assert.equal(q.max_tokens, 4096);
});

test("anthropic stream: live text, tool_calls chunk, finish chunk, usage, heartbeats", async () => {
  handler = async (_q, res) => {
    res.writeHead(200, { "Content-Type": "text/event-stream" });
    const send = (ev: string, d: unknown) => res.write(`event: ${ev}\ndata: ${JSON.stringify(d)}\n\n`);
    send("message_start", { type: "message_start", message: { id: "msg_s", usage: { input_tokens: 5 } } });
    send("content_block_delta", { type: "content_block_delta", index: 0, delta: { type: "text_delta", text: "He" } });
    await new Promise((r) => setTimeout(r, 900));
    send("content_block_start", { type: "content_block_start", index: 1, content_block: { type: "tool_use", id: "tu1", name: "f" } });
    send("content_block_delta", { type: "content_block_delta", index: 1, delta: { type: "input_json_delta", partial_json: '{"a":' } });
    send("content_block_delta", { type: "content_block_delta", index: 1, delta: { type: "input_json_delta", partial_json: "1}" } });
    send("message_delta", { type: "message_delta", delta: { stop_reason: "tool_use" }, usage: { output_tokens: 9 } });
    send("message_stop", { type: "message_stop" });
    res.end();
  };
  const r = await chat({ model: "anthropic/x", stream: true, stream_options: { include_usage: true }, messages: [{ role: "user", content: "q" }] },
    env({ HEARTBEAT_DELAY: "50ms", HEARTBEAT_INTERVAL: "300ms" }));
  assert.match(r.headers.get("content-type") ?? "", /text\/event-stream/);
  const { data, comments } = sse(await r.text());
  assert.ok(comments >= 2, `heartbeats: ${comments}`);
  assert.equal(data.at(-1), "[DONE]");
  const chunks = data.slice(0, -1).map((d) => JSON.parse(d));
  assert.equal(chunks.length, 5);
  assert.equal(chunks[1].choices[0].delta.content, "He");
  const tc = chunks[2].choices[0].delta.tool_calls[0];
  assert.equal(tc.id, "tu1");
  assert.equal(tc.function.arguments, '{"a":1}');
  assert.equal(chunks[2].choices[0].finish_reason, null);
  assert.equal(chunks[3].choices[0].finish_reason, "tool_calls");
  assert.equal(chunks[4].usage.total_tokens, 14);
});

test("openai stream passthrough drops upstream comments, forwards stream flags", async () => {
  handler = (_q, res) => {
    res.writeHead(200, { "Content-Type": "text/event-stream" });
    res.end(': ping\n\ndata: {"choices":[{"index":0,"delta":{"content":"A"},"finish_reason":null}]}\n\ndata: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}\n\ndata: [DONE]\n\n');
  };
  const r = await chat({ stream: true, stream_options: { include_usage: true }, messages: [{ role: "user", content: "q" }] });
  const { data } = sse(await r.text());
  assert.deepEqual(data.length, 3);
  assert.equal(data[2], "[DONE]");
  assert.equal(last.body.stream, true);
  assert.ok(last.body.stream_options);
});

test("non-stream keepalive: whitespace prefix, still valid JSON", async () => {
  handler = async (_q, res) => {
    await new Promise((r) => setTimeout(r, 900));
    res.end(JSON.stringify({ id: "x", choices: [{ index: 0, message: { role: "assistant", content: "done" }, finish_reason: "stop" }] }));
  };
  const r = await chat({ messages: [{ role: "user", content: "q" }] }, env({ HEARTBEAT_DELAY: "50ms", HEARTBEAT_INTERVAL: "300ms" }));
  assert.equal(r.status, 200);
  assert.equal(r.headers.get("x-keepalive"), "1");
  const t = await r.text();
  assert.ok(t.startsWith("\n"));
  assert.equal(JSON.parse(t).choices[0].message.content, "done");
});

test("non-stream timeout → 504 before commit", async () => {
  handler = () => {};
  const r = await chat({ messages: [{ role: "user", content: "q" }] }, env({ NONSTREAM_TIMEOUT: "300ms", NONSTREAM_HEARTBEAT: "false" }));
  assert.equal(r.status, 504);
  assert.equal((await r.json()).error.code, "upstream_timeout");
});

test("stream idle timeout → in-band error + [DONE]", async () => {
  handler = (_q, res) => {
    res.writeHead(200, { "Content-Type": "text/event-stream" });
    res.write('data: {"choices":[{"index":0,"delta":{"content":"A"}}]}\n\n');
  };
  const r = await chat({ stream: true, messages: [{ role: "user", content: "q" }] }, env({ STREAM_IDLE_TIMEOUT: "300ms" }));
  const { data } = sse(await r.text());
  assert.match(data.at(-2)!, /upstream_idle_timeout/);
  assert.equal(data.at(-1), "[DONE]");
});

test("retry on 503, upstream 401 → 502", async () => {
  let n = 0;
  handler = (_q, res) => {
    if (++n === 1) {
      res.statusCode = 503;
      return res.end();
    }
    res.end(JSON.stringify({ choices: [] }));
  };
  const r = await chat({ messages: [{ role: "user", content: "q" }] });
  assert.equal(r.status, 200);
  assert.equal(n, 2);

  handler = (_q, res) => {
    res.statusCode = 401;
    res.end(JSON.stringify({ error: { message: "bad key" } }));
  };
  const r2 = await chat({ messages: [{ role: "user", content: "q" }] });
  assert.equal(r2.status, 502);
  assert.equal((await r2.json()).error.code, "upstream_auth_failed");
});

test("models cached; status ok", async () => {
  let calls = 0;
  handler = (_q, res) => {
    calls++;
    res.end(JSON.stringify({ object: "list", data: [{ id: "m" }] }));
  };
  const get = (route: "models" | "status") => handle(route, new Request("http://x/v1/" + route, { headers: { Authorization: `Bearer ${TOK}` } }), env());
  assert.equal((await get("models")).status, 200);
  assert.equal((await get("models")).status, 200);
  assert.equal(calls, 1);
  assert.equal((await (await get("status")).json()).status, "ok");
});
