// OpenAI ⇄ Anthropic Messages conversion.
import { contentText, usage, type ChatCompletion, type ChatRequest, type Chunk, type Content, type ContentPart, type Message, type OutToolCall, type Tool } from "./openai.server";

type Block = Record<string, unknown> & { type: string };
type AMessage = { role: "user" | "assistant"; content: Block[] };

export const newId = (prefix: string) => `${prefix}_${crypto.randomUUID().replace(/-/g, "")}`;

export function convertRequest(r: ChatRequest, model: string, defaultMaxTokens: number): Record<string, unknown> {
  const { system, messages } = convertMessages(r.messages);
  const tools = convertTools(r.tools);
  const toolChoice = tools ? convertToolChoice(r.toolChoice, r.parallelToolCalls) : undefined;
  const md = r.raw.metadata as { user_id?: unknown } | undefined;
  return {
    model,
    max_tokens: r.maxTokens ?? defaultMaxTokens,
    messages,
    ...(system ? { system } : {}),
    ...(r.temperature !== undefined ? { temperature: Math.min(r.temperature, 1) } : {}), // Anthropic range 0..1
    ...(r.topP !== undefined ? { top_p: r.topP } : {}),
    ...(r.stop?.length ? { stop_sequences: r.stop } : {}),
    ...(tools ? { tools } : {}),
    ...(toolChoice ? { tool_choice: toolChoice } : {}),
    ...(typeof md?.user_id === "string" ? { metadata: { user_id: md.user_id } } : {}),
    ...(r.stream ? { stream: true } : {}),
  };
}

function convertTools(tools?: Tool[]) {
  const out = (tools ?? [])
    .filter((t) => (t.type ?? "function") === "function" && t.function?.name)
    .map((t) => ({
      name: t.function!.name,
      ...(t.function!.description ? { description: t.function!.description } : {}),
      input_schema: (t.function!.parameters as object) ?? { type: "object", properties: {} },
    }));
  return out.length ? out : undefined;
}

function convertToolChoice(choice: unknown, parallel?: boolean): Record<string, unknown> | undefined {
  const np = parallel === false ? { disable_parallel_tool_use: true } : {};
  if (choice === "none") return { type: "none" };
  if (choice === "required") return { type: "any", ...np };
  if (choice && typeof choice === "object") {
    const name = (choice as { function?: { name?: string } }).function?.name;
    if (name) return { type: "tool", name, ...np };
  }
  if (choice === "auto" || parallel === false) return { type: "auto", ...np };
  return undefined;
}

/** system/developer → system; tool → tool_result; consecutive same-role turns merged. */
export function convertMessages(msgs: Message[]): { system: string; messages: AMessage[] } {
  const system: string[] = [];
  const out: AMessage[] = [];
  const push = (role: AMessage["role"], blocks: Block[]) => {
    if (!blocks.length) return;
    const last = out[out.length - 1];
    if (last?.role === role) last.content.push(...blocks);
    else out.push({ role, content: [...blocks] });
  };

  for (const m of msgs) {
    switch (m.role) {
      case "system":
      case "developer": {
        const t = contentText(m.content);
        if (t) system.push(t);
        break;
      }
      case "tool":
        push("user", [{ type: "tool_result", tool_use_id: m.tool_call_id ?? "", content: toolResultContent(m.content) }]);
        break;
      case "assistant": {
        const blocks: Block[] = [];
        const t = contentText(m.content).trim();
        if (t) blocks.push({ type: "text", text: t });
        for (const tc of m.tool_calls ?? []) {
          let input: unknown = {};
          try {
            const v = tc.function.arguments ? JSON.parse(tc.function.arguments) : {};
            if (v && typeof v === "object" && !Array.isArray(v)) input = v;
          } catch {
            /* keep {} */
          }
          blocks.push({ type: "tool_use", id: tc.id || newId("toolu"), name: tc.function.name, input });
        }
        push("assistant", blocks);
        break;
      }
      default:
        push("user", userBlocks(m.content));
    }
  }
  if (out.length && out[0].role !== "user") out.unshift({ role: "user", content: [{ type: "text", text: "(continue)" }] });
  return { system: system.join("\n\n"), messages: out };
}

function toolResultContent(c: Content): string | Block[] {
  if (Array.isArray(c) && c.length) {
    const blocks = partsToBlocks(c);
    if (blocks.length) return blocks;
  }
  return contentText(c);
}

function userBlocks(c: Content): Block[] {
  if (c == null) return [];
  if (typeof c === "string") return c ? [{ type: "text", text: c }] : [];
  return partsToBlocks(c);
}

function partsToBlocks(parts: ContentPart[]): Block[] {
  const out: Block[] = [];
  for (const p of parts) {
    if (p.type === "text") {
      if (typeof p.text === "string" && p.text) out.push({ type: "text", text: p.text });
    } else if (p.type === "image_url") {
      const iu = p.image_url as string | { url?: string } | undefined;
      const url = typeof iu === "string" ? iu : iu?.url;
      if (!url) continue;
      const m = /^data:([^;,]+);base64,(.*)$/s.exec(url);
      out.push({ type: "image", source: m ? { type: "base64", media_type: m[1], data: m[2] } : { type: "url", url } });
    } else if (typeof p.type === "string" && p.type) {
      out.push(p as Block); // already Anthropic-shaped
    }
  }
  return out;
}

// ---- responses ----

export function finishReason(stop?: string | null): string {
  switch (stop) {
    case "max_tokens":
    case "model_context_window_exceeded":
      return "length";
    case "tool_use":
      return "tool_calls";
    case "refusal":
      return "content_filter";
    default:
      return "stop";
  }
}

interface AResponse {
  id?: string;
  content?: Array<{ type: string; text?: string; id?: string; name?: string; input?: unknown }>;
  stop_reason?: string | null;
  usage?: { input_tokens?: number; output_tokens?: number };
}

export function convertResponse(model: string, r: AResponse): ChatCompletion {
  let text = "";
  const calls: OutToolCall[] = [];
  for (const c of r.content ?? []) {
    if (c.type === "text") text += c.text ?? "";
    else if (c.type === "tool_use")
      calls.push({ id: c.id || newId("call"), type: "function", function: { name: c.name ?? "tool", arguments: JSON.stringify(c.input ?? {}) } });
  }
  return {
    id: r.id || newId("chatcmpl"),
    object: "chat.completion",
    created: Math.floor(Date.now() / 1000),
    model,
    choices: [{ index: 0, message: { role: "assistant", content: text || null, ...(calls.length ? { tool_calls: calls } : {}) }, finish_reason: finishReason(r.stop_reason) }],
    usage: usage(r.usage?.input_tokens, r.usage?.output_tokens),
  };
}

export interface AStreamEvent {
  type?: string;
  index?: number;
  message?: { id?: string; usage?: { input_tokens?: number; output_tokens?: number } };
  content_block?: { type?: string; id?: string; name?: string };
  delta?: { type?: string; text?: string; partial_json?: string; stop_reason?: string | null };
  usage?: { input_tokens?: number; output_tokens?: number };
  error?: { type?: string; message?: string };
}

export class UpstreamStreamError extends Error {
  constructor(readonly code: string, message: string) {
    super(message);
  }
}

/**
 * Anthropic stream events → OpenAI chunks. Text is forwarded live; tool calls are buffered and
 * emitted at the end as one chunk with tool_calls (finish_reason null) followed by one empty chunk
 * carrying finish_reason.
 */
export class StreamConverter {
  private id = newId("chatcmpl");
  private created = Math.floor(Date.now() / 1000);
  private sentRole = false;
  private tools = new Map<number, { id: string; name: string; args: string }>();
  private stop: string | null | undefined;
  inputTokens = 0;
  outputTokens = 0;
  finish = "";
  toolCalls = 0;

  constructor(private model: string, private includeUsage: boolean) {}

  private chunk(delta: Chunk["choices"][0]["delta"], finish: string | null = null): Chunk {
    return { id: this.id, object: "chat.completion.chunk", created: this.created, model: this.model, choices: [{ index: 0, delta, finish_reason: finish }] };
  }

  private role(out: Chunk[]) {
    if (!this.sentRole) {
      this.sentRole = true;
      out.push(this.chunk({ role: "assistant", content: "" }));
    }
  }

  handle(ev: AStreamEvent): Chunk[] {
    const out: Chunk[] = [];
    switch (ev.type) {
      case "message_start":
        if (ev.message?.id) this.id = ev.message.id;
        this.inputTokens = ev.message?.usage?.input_tokens ?? this.inputTokens;
        this.outputTokens = ev.message?.usage?.output_tokens ?? this.outputTokens;
        this.role(out);
        break;
      case "content_block_start":
        if (ev.content_block?.type === "tool_use")
          this.tools.set(ev.index ?? this.tools.size, { id: ev.content_block.id || newId("call"), name: ev.content_block.name ?? "tool", args: "" });
        break;
      case "content_block_delta":
        if (ev.delta?.type === "text_delta" && ev.delta.text) {
          this.role(out);
          out.push(this.chunk({ content: ev.delta.text }));
        } else if (ev.delta?.type === "input_json_delta") {
          const b = this.tools.get(ev.index ?? 0);
          if (b) b.args += ev.delta.partial_json ?? "";
        }
        break;
      case "message_delta":
        if (ev.delta?.stop_reason) this.stop = ev.delta.stop_reason;
        if (ev.usage?.input_tokens) this.inputTokens = ev.usage.input_tokens;
        if (ev.usage?.output_tokens !== undefined) this.outputTokens = ev.usage.output_tokens;
        break;
      case "error":
        throw new UpstreamStreamError(ev.error?.type ?? "upstream_error", ev.error?.message ?? "upstream stream error");
    }
    return out;
  }

  finishChunks(): Chunk[] {
    const out: Chunk[] = [];
    this.role(out);
    if (this.tools.size) {
      const calls: OutToolCall[] = [...this.tools.entries()]
        .sort(([a], [b]) => a - b)
        .map(([, b], i) => ({ index: i, id: b.id, type: "function", function: { name: b.name, arguments: b.args || "{}" } }));
      this.toolCalls = calls.length;
      out.push(this.chunk({ tool_calls: calls }, null));
      this.finish = this.stop === "max_tokens" ? "length" : "tool_calls";
    } else {
      this.finish = finishReason(this.stop);
    }
    out.push(this.chunk({}, this.finish));
    if (this.includeUsage) {
      out.push({ id: this.id, object: "chat.completion.chunk", created: this.created, model: this.model, choices: [], usage: usage(this.inputTokens, this.outputTokens) });
    }
    return out;
  }
}
