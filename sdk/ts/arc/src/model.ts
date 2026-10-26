// The platform's model: an OpenAI-compatible endpoint (the guardian, in a cluster) that every
// call reaches with the session header. The TypeScript twin of sdk/go/arc's model.go.

import * as http from "node:http";
import * as https from "node:https";
import { Readable } from "node:stream";
import type { Runtime } from "./runtime.ts";
import type { BoundTool } from "./tools.ts";

/** How many times chat hands the model tool results before giving up. */
export const MAX_TOOL_ROUNDS = 8;
/** Where the platform's guardian lists the session's model calls it holds for approval (contract 0.3, §3a). */
export const HOLDS_PATH = "/agentidp/v1/holds";

export interface ToolCall {
  id: string;
  type: string;
  function: { name: string; arguments: string };
}

export interface ChatMessage {
  role: string;
  content: string;
  tool_calls?: ToolCall[];
  tool_call_id?: string;
}

/** A model call a guardian holds for a person's approval: the ApprovalRequest it waits on. */
export interface Hold {
  namespace: string;
  name: string;
  rule: string;
  reason: string;
  since: string;
  expiresAt?: string;
}

/**
 * fetch for model calls, with no deadline of its own. Node's fetch ends a call whose answer has
 * not begun in five minutes; a model call takes as long as the model does, or as long as a
 * guardian holds it for approval, and ends with the turn (its signal): a cancel and the turn
 * timeout end a turn, not the client (contract 0.3, ARC-16). Pass it to a framework's model
 * provider (its `fetch` option).
 */
export const modelFetch: typeof fetch = async (input, init) => {
  const req = new Request(input, init);
  const url = new URL(req.url);
  const body = req.body ? Buffer.from(await req.arrayBuffer()) : undefined;
  const headers: Record<string, string> = {};
  req.headers.forEach((v, k) => (headers[k] = v));
  if (body) headers["content-length"] = String(body.length);
  const client = url.protocol === "https:" ? https : http;
  return new Promise<Response>((resolve, reject) => {
    const out = client.request(url, { method: req.method, headers, signal: init?.signal ?? undefined }, (res) => {
      const resHeaders = new Headers();
      for (const [k, v] of Object.entries(res.headers)) {
        for (const one of Array.isArray(v) ? v : v === undefined ? [] : [v]) resHeaders.append(k, one);
      }
      const noBody = req.method === "HEAD" || res.statusCode === 204 || res.statusCode === 304;
      resolve(new Response(noBody ? null : (Readable.toWeb(res) as ReadableStream), {
        status: res.statusCode ?? 0, statusText: res.statusMessage, headers: resHeaders }));
    });
    out.on("error", reject);
    out.end(body);
  });
};

/** The session's held model calls: none when there are none, and when the model endpoint is not a guardian. */
export async function holds(rt: Runtime, sessionID: string, signal?: AbortSignal): Promise<Hold[]> {
  if (!sessionID || !rt.modelBaseURL) return [];
  try {
    const u = new URL(rt.modelBaseURL);
    u.pathname = HOLDS_PATH;
    u.search = new URLSearchParams({ session: sessionID }).toString();
    const timeout = AbortSignal.timeout(3000);
    const resp = await fetch(u, { signal: signal ? AbortSignal.any([signal, timeout]) : timeout });
    if (resp.status !== 200) return [];
    const out = (await resp.json()) as { holds?: Hold[] };
    return out.holds ?? [];
  } catch {
    return [];
  }
}

/**
 * Asks the model to answer messages, with the session header so the platform attributes the
 * usage to the session. When tools are given the model may call them: each round offers them as
 * functions, runs the calls the model makes and hands it the results, until it answers in text.
 */
export async function chat(rt: Runtime, messages: ChatMessage[], sessionID: string, tools: BoundTool[] = [],
  signal?: AbortSignal): Promise<string> {
  const byName = new Map(tools.map((t) => [t.name, t]));
  const offered = tools.map((t) => ({ type: "function", function: { name: t.name, description: t.description, parameters: t.parameters } }));
  const convo = [...messages];
  for (let round = 0; round < MAX_TOOL_ROUNDS; round++) {
    const msg = await chatCompletion(rt, { model: rt.modelName, messages: convo, ...(offered.length ? { tools: offered } : {}) }, sessionID, signal);
    if (!msg.tool_calls?.length) return msg.content;
    convo.push({ role: "assistant", content: msg.content, tool_calls: msg.tool_calls });
    for (const call of msg.tool_calls) {
      convo.push({ role: "tool", tool_call_id: call.id, content: await runTool(byName, call, signal) });
    }
  }
  throw new Error(`the model was still calling tools after ${MAX_TOOL_ROUNDS} rounds`);
}

/** Runs one call; a failure is the model's to see, as the call's result. */
async function runTool(byName: Map<string, BoundTool>, call: ToolCall, signal?: AbortSignal): Promise<string> {
  const tool = byName.get(call.function.name);
  if (!tool) return `error: no tool named "${call.function.name}"`;
  let args: Record<string, unknown> = {};
  if (call.function.arguments) {
    try {
      args = JSON.parse(call.function.arguments);
    } catch (e) {
      return `error: arguments are not a JSON object: ${(e as Error).message}`;
    }
  }
  try {
    return await tool.call(args, signal);
  } catch (e) {
    return `error: ${(e as Error).message}`;
  }
}

async function chatCompletion(rt: Runtime, body: unknown, sessionID: string, signal?: AbortSignal): Promise<ChatMessage> {
  if (!rt.modelBaseURL) throw new Error("AGENTIDP_MODEL_BASE_URL is not set");
  let resp: Response;
  try {
    resp = await modelFetch(`${rt.modelBaseURL}/chat/completions`, { method: "POST", signal,
      headers: { "Content-Type": "application/json", Authorization: `Bearer ${rt.apiKey}`, ...rt.modelHeaders(sessionID) },
      body: JSON.stringify(body) });
  } catch (e) {
    if (signal?.aborted) throw e;
    throw new Error(`model endpoint unreachable: ${(e as Error).message}`);
  }
  const payload = await resp.text();
  if (resp.status !== 200) throw new Error(`model endpoint returned ${resp.status}: ${payload.slice(0, 300)}`);
  const cc = JSON.parse(payload) as { choices?: { message: { content?: string | null; tool_calls?: ToolCall[] } }[] };
  const m = cc.choices?.[0]?.message;
  if (!m) throw new Error("model response had no choices");
  return { role: "assistant", content: m.content ?? "", tool_calls: m.tool_calls };
}
