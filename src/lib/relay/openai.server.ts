// OpenAI-compatible request parsing and validation. Unknown fields are kept for passthrough.

export const MAX_MESSAGE_CHARS = 1_000_000;
export const MAX_MESSAGES = 500;
export const MAX_TOOLS = 128;
export const MAX_STOP = 4;

export type ContentPart = Record<string, unknown> & { type?: string };
export type Content = string | ContentPart[] | null | undefined;

export interface ToolCall {
  index?: number;
  id?: string;
  type?: string;
  function: { name: string; arguments?: string };
}

export interface Message {
  role: "system" | "developer" | "user" | "assistant" | "tool";
  content?: Content;
  name?: string;
  tool_call_id?: string;
  tool_calls?: ToolCall[];
  [k: string]: unknown;
}

export interface Tool {
  type?: string;
  function?: { name: string; description?: string; parameters?: unknown; strict?: boolean };
  [k: string]: unknown;
}

export interface ChatRequest {
  model: string;
  messages: Message[];
  stream: boolean;
  includeUsage: boolean;
  maxTokens?: number;
  temperature?: number;
  topP?: number;
  stop?: string[];
  tools?: Tool[];
  toolChoice?: unknown;
  parallelToolCalls?: boolean;
  raw: Record<string, unknown>;
}

export class ValidationError extends Error {
  constructor(readonly issues: string[]) {
    super(issues.join("; "));
  }
}

const ROLES = new Set(["system", "developer", "user", "assistant", "tool"]);
const isObj = (v: unknown): v is Record<string, unknown> => typeof v === "object" && v !== null && !Array.isArray(v);
const isNum = (v: unknown): v is number => typeof v === "number" && Number.isFinite(v);

export function parseChatRequest(raw: unknown, defaultModel: string): ChatRequest {
  if (!isObj(raw)) throw new ValidationError(["body must be a JSON object"]);
  const issues: string[] = [];
  const bad = (s: string) => issues.push(s);
  const present = (k: string) => raw[k] !== undefined && raw[k] !== null;

  // model
  let model = defaultModel;
  if (present("model")) {
    if (typeof raw.model !== "string") bad("model: must be a string");
    else if (raw.model.trim()) model = raw.model.trim();
  }
  if (model.length > 100) bad("model: too long (max 100)");

  // messages
  const messages = Array.isArray(raw.messages) ? (raw.messages as Message[]) : [];
  if (!Array.isArray(raw.messages)) bad("messages: must be an array");
  else if (messages.length === 0) bad("messages: at least one message is required");
  if (messages.length > MAX_MESSAGES) bad(`messages: too many (max ${MAX_MESSAGES})`);
  messages.forEach((m, i) => validateMessage(m, `messages[${i}]`, bad));

  // stream
  if (present("stream") && typeof raw.stream !== "boolean") bad("stream: must be a boolean");
  const stream = raw.stream === true;
  let includeUsage = false;
  if (present("stream_options")) {
    if (!isObj(raw.stream_options)) bad("stream_options: must be an object");
    else includeUsage = raw.stream_options.include_usage === true;
  }

  // numbers
  const posInt = (k: string) => {
    if (!present(k)) return undefined;
    const v = raw[k];
    if (!Number.isInteger(v) || (v as number) <= 0) {
      bad(`${k}: must be a positive integer`);
      return undefined;
    }
    return v as number;
  };
  const maxTokens = posInt("max_tokens") ?? posInt("max_completion_tokens");
  const range = (k: string, lo: number, hi: number) => {
    if (!present(k)) return undefined;
    const v = raw[k];
    if (!isNum(v) || v < lo || v > hi) {
      bad(`${k}: must be between ${lo} and ${hi}`);
      return undefined;
    }
    return v;
  };
  const temperature = range("temperature", 0, 2);
  const topP = range("top_p", 0, 1);

  // stop
  let stop: string[] | undefined;
  if (present("stop")) {
    if (typeof raw.stop === "string") stop = [raw.stop];
    else if (Array.isArray(raw.stop) && raw.stop.every((s) => typeof s === "string")) stop = raw.stop as string[];
    else bad("stop: must be a string or array of strings");
    if (stop && stop.length > MAX_STOP) bad(`stop: at most ${MAX_STOP} sequences`);
  }

  // tools
  let tools: Tool[] | undefined;
  if (present("tools")) {
    if (!Array.isArray(raw.tools)) bad("tools: must be an array");
    else {
      tools = raw.tools as Tool[];
      if (tools.length > MAX_TOOLS) bad(`tools: at most ${MAX_TOOLS}`);
      tools.forEach((t, i) => {
        if (!isObj(t)) return bad(`tools[${i}]: must be an object`);
        if (t.type !== undefined && t.type !== "function") return; // non-function tools passed through
        if (!isObj(t.function) || typeof t.function.name !== "string" || !t.function.name.trim()) bad(`tools[${i}].function.name: required`);
      });
    }
  }

  const toolChoice = present("tool_choice") ? raw.tool_choice : undefined;
  if (toolChoice !== undefined) {
    if (typeof toolChoice === "string") {
      if (!["auto", "none", "required"].includes(toolChoice)) bad(`tool_choice: invalid value "${toolChoice}"`);
    } else if (isObj(toolChoice)) {
      const fn = toolChoice.function;
      if (toolChoice.type === "function" && (!isObj(fn) || typeof fn.name !== "string" || !fn.name)) bad("tool_choice: function.name required");
    } else bad("tool_choice: must be a string or object");
  }

  let parallelToolCalls: boolean | undefined;
  if (present("parallel_tool_calls")) {
    if (typeof raw.parallel_tool_calls !== "boolean") bad("parallel_tool_calls: must be a boolean");
    else parallelToolCalls = raw.parallel_tool_calls;
  }

  if (issues.length) throw new ValidationError(issues);
  return { model, messages, stream, includeUsage, maxTokens, temperature, topP, stop, tools, toolChoice, parallelToolCalls, raw };
}

function validateMessage(m: unknown, p: string, bad: (s: string) => void) {
  if (!isObj(m)) return bad(`${p}: must be an object`);
  if (typeof m.role !== "string" || !ROLES.has(m.role)) bad(`${p}.role: invalid "${String(m.role)}"`);
  if (m.role === "tool" && (typeof m.tool_call_id !== "string" || !m.tool_call_id)) bad(`${p}.tool_call_id: required for tool messages`);
  for (const k of ["name", "tool_call_id"]) {
    if (m[k] !== undefined && (typeof m[k] !== "string" || (m[k] as string).length > 256)) bad(`${p}.${k}: must be a string (max 256)`);
  }
  const c = m.content;
  if (c !== undefined && c !== null) {
    if (typeof c === "string") {
      if (c.length > MAX_MESSAGE_CHARS) bad(`${p}.content: too long (max ${MAX_MESSAGE_CHARS} chars)`);
    } else if (Array.isArray(c)) {
      if (!c.every(isObj)) bad(`${p}.content: array items must be objects`);
      else if (JSON.stringify(c).length > MAX_MESSAGE_CHARS * 4) bad(`${p}.content: too large`);
    } else bad(`${p}.content: must be a string, array or null`);
  }
  if (m.tool_calls !== undefined) {
    if (!Array.isArray(m.tool_calls)) bad(`${p}.tool_calls: must be an array`);
    else
      m.tool_calls.forEach((tc, j) => {
        if (!isObj(tc) || !isObj(tc.function) || typeof tc.function.name !== "string" || !tc.function.name)
          bad(`${p}.tool_calls[${j}].function.name: required`);
      });
  }
}

/** Flattens message content to text (used for system / tool content). */
export function contentText(c: Content): string {
  if (c == null) return "";
  if (typeof c === "string") return c;
  return c.map((p) => (typeof p.text === "string" ? p.text : p.type === "text" ? "" : JSON.stringify(p))).join("");
}

/** Passthrough body for OpenAI-compatible upstreams. */
export function upstreamBody(r: ChatRequest): Record<string, unknown> {
  const out: Record<string, unknown> = { ...r.raw, model: r.model };
  if (r.maxTokens !== undefined) {
    out.max_tokens = r.maxTokens;
    delete out.max_completion_tokens;
  }
  if (r.stream) out.stream = true;
  else {
    delete out.stream;
    delete out.stream_options;
  }
  return out;
}

// ---- Response shapes ----

export interface Usage {
  prompt_tokens: number;
  completion_tokens: number;
  total_tokens: number;
}
export const usage = (i = 0, o = 0): Usage => ({ prompt_tokens: i, completion_tokens: o, total_tokens: i + o });

export interface OutToolCall {
  index?: number;
  id: string;
  type: "function";
  function: { name: string; arguments: string };
}

export interface ChatCompletion {
  id: string;
  object: "chat.completion";
  created: number;
  model: string;
  choices: Array<{
    index: number;
    message: { role: "assistant"; content: string | null; tool_calls?: OutToolCall[] };
    finish_reason: string;
  }>;
  usage: Usage;
}

export interface Chunk {
  id: string;
  object: "chat.completion.chunk";
  created: number;
  model: string;
  choices: Array<{ index: number; delta: { role?: "assistant"; content?: string; tool_calls?: OutToolCall[] }; finish_reason: string | null }>;
  usage?: Usage | null;
}
