// The bound tools' clients: MCP 2026-07-28 over Streamable HTTP (tools/list and tools/call,
// stateless) and UTCP manuals with http call templates, each call presenting the binding's
// token the one way the contract says. The TypeScript twin of sdk/go/arc's tools.go.

import { AsyncLocalStorage } from "node:async_hooks";
import type { ToolBinding } from "./runtime.ts";

export const MCP_PROTOCOL_VERSION = "2026-07-28";
const TOOL_TIMEOUT_MS = 60_000;

/**
 * Intutic's tool-call gate, set when the agent's GuardrailPolicy runs them (intutic.toolGates):
 * every call to a bound tool is asked about first, and one it refuses or holds answers as the
 * tool's own error does. Fail-closed: a gate that cannot answer refuses the call. The twin of arc_shim's
 * intutic_gate.
 */
export const GATE_URL_ENV = "AGENTIDP_INTUTIC_GATE_URL";

/** The session of the turn a tool call is made in, for the gate (the server runs each turn in it). */
export const turnSession = new AsyncLocalStorage<string>();

/** Asks the gate whether a call to tool may run: "" when it may (or no gate is set), else the gate's refusal. */
export async function intuticGate(tool: string, args: Record<string, unknown>, signal?: AbortSignal): Promise<string> {
  const url = process.env[GATE_URL_ENV];
  if (!url) return "";
  let answer: Json;
  try {
    answer = await httpJSON("POST", url, "", { tool, input: args, session: turnSession.getStore() ?? "" }, {}, signal);
  } catch (e) {
    return `[Intutic Governance] BLOCKED: the tool-call gate could not be reached (${(e as Error).message}); ${tool} was not run`;
  }
  return answer.allowed ? "" : answer.message || `[Intutic Governance] BLOCKED: ${tool} was refused`;
}

/** One tool the model may call: its name, description, JSON-schema parameters, and call, which runs it with the model's arguments and answers its result as text. */
export interface BoundTool {
  name: string;
  description: string;
  parameters: Record<string, unknown>;
  binding: string;
  call(args: Record<string, unknown>, signal?: AbortSignal): Promise<string>;
}

type Json = Record<string, any>;

/** Sends body (none for undefined) and decodes a JSON reply, or the last event of a server-sent-events one. */
export async function httpJSON(method: string, url: string, token: string, body?: unknown,
  extra: Record<string, string> = {}, signal?: AbortSignal): Promise<Json> {
  const headers: Record<string, string> = { Accept: "application/json, text/event-stream", ...extra };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  if (token) headers.Authorization = `Bearer ${token}`;
  const timeout = AbortSignal.timeout(TOOL_TIMEOUT_MS);
  let resp: Response;
  try {
    resp = await fetch(url, { method, headers, body: body === undefined ? undefined : JSON.stringify(body),
      signal: signal ? AbortSignal.any([signal, timeout]) : timeout });
  } catch (e) {
    throw new Error(`${url} unreachable: ${(e as Error).message}`);
  }
  const raw = await resp.text();
  if (resp.status >= 300) throw new Error(`${url} returned ${resp.status}: ${raw.slice(0, 300)}`);
  if (!raw.trim()) return {};
  if ((resp.headers.get("content-type") ?? "").includes("text/event-stream")) {
    let out: Json = {};
    for (const line of raw.split("\n")) {
      if (!line.startsWith("data:")) continue;
      try {
        out = JSON.parse(line.slice(5).trim());
      } catch {
        // not a JSON event
      }
    }
    return out;
  }
  try {
    return JSON.parse(raw);
  } catch (e) {
    throw new Error(`${url}: decoding reply: ${(e as Error).message}`);
  }
}

/** A value for an Mcp-* header: as is when it is plain visible ASCII, else in the 2026-07-28 Base64 sentinel form. */
export function mcpHeaderValue(v: string): string {
  const plain = v !== "" && v.trim() === v && !v.startsWith("=?base64?") && /^[\x20-\x7e]*$/.test(v);
  return plain ? v : `=?base64?${Buffer.from(v, "utf8").toString("base64")}?=`;
}

class MCPClient {
  private nextID = 0;
  private binding: ToolBinding;

  constructor(binding: ToolBinding) {
    this.binding = binding;
  }

  private async rpc(method: string, params: Json, signal?: AbortSignal): Promise<Json> {
    const p = { ...params, _meta: {
      "io.modelcontextprotocol/protocolVersion": MCP_PROTOCOL_VERSION,
      "io.modelcontextprotocol/clientInfo": { name: "arc-ts", version: "0.1.0" },
      "io.modelcontextprotocol/clientCapabilities": {},
    } };
    const headers: Record<string, string> = { "Mcp-Protocol-Version": MCP_PROTOCOL_VERSION, "Mcp-Method": method };
    if (method === "tools/call" && typeof params.name === "string") headers["Mcp-Name"] = mcpHeaderValue(params.name);
    const reply = await httpJSON("POST", this.binding.url, this.binding.token,
      { jsonrpc: "2.0", id: ++this.nextID, method, params: p }, headers, signal);
    if (reply.error) throw new Error(`${this.binding.name}: ${method}: ${reply.error.message}`);
    return reply.result ?? {};
  }

  async tools(signal?: AbortSignal): Promise<BoundTool[]> {
    const listed = await this.rpc("tools/list", {}, signal);
    return (listed.tools ?? []).map((spec: Json) => ({
      name: String(spec.name ?? ""), description: String(spec.description ?? ""), parameters: schemaOf(spec.inputSchema),
      binding: this.binding.name, call: (args: Json, s?: AbortSignal) => this.call(String(spec.name ?? ""), args, s),
    }));
  }

  private async call(name: string, args: Json, signal?: AbortSignal): Promise<string> {
    const result = await this.rpc("tools/call", { name, arguments: args }, signal);
    const text = (result.content ?? []).filter((c: Json) => c?.type === "text").map((c: Json) => String(c.text ?? "")).join("");
    return result.isError ? `error: ${text}` : text;
  }
}

async function utcpTools(binding: ToolBinding, signal?: AbortSignal): Promise<BoundTool[]> {
  const manual = await httpJSON("GET", binding.url, binding.token, undefined, {}, signal);
  return (manual.tools ?? []).map((spec: Json) => ({
    name: String(spec.name ?? ""), description: String(spec.description ?? ""), parameters: schemaOf(spec.inputs),
    binding: binding.name, call: (args: Json, s?: AbortSignal) => utcpCall(spec.tool_call_template ?? {}, binding.token, args, s),
  }));
}

/** Runs one http call template, presenting the token where its auth says to. */
async function utcpCall(template: Json, token: string, args: Json, signal?: AbortSignal): Promise<string> {
  if (template.call_template_type !== "http") throw new Error(`UTCP call template "${template.call_template_type}" is not supported (http only)`);
  const extra: Record<string, string> = {};
  const auth = template.auth ?? {};
  if (auth.auth_type === "api_key" && (!auth.location || auth.location === "header")) {
    extra[auth.var_name || "Authorization"] = String(auth.api_key ?? "").replaceAll("${TOKEN}", token);
  }
  const method = String(template.http_method || "POST").toUpperCase();
  const reply = await httpJSON(method, String(template.url ?? ""), "", method === "GET" ? undefined : args, extra, signal);
  return typeof reply.text === "string" ? reply.text : JSON.stringify(reply);
}

function schemaOf(v: unknown): Record<string, unknown> {
  return v && typeof v === "object" && Object.keys(v).length > 0 ? (v as Record<string, unknown>) : { type: "object", properties: {} };
}

/** Every binding's tools, narrowed and named; complete is false when a binding could not be reached. */
export async function boundTools(bindings: ToolBinding[], signal?: AbortSignal): Promise<{ tools: BoundTool[]; complete: boolean }> {
  const tools: BoundTool[] = [];
  let complete = true;
  for (const binding of bindings) {
    if (!binding.url) continue;
    try {
      const found = binding.protocol === "utcp" ? await utcpTools(binding, signal) : await new MCPClient(binding).tools(signal);
      tools.push(...found.filter((t) => binding.allowed.length === 0 || binding.allowed.includes(t.name)));
    } catch (e) {
      console.error(`arc: tool binding ${binding.name}: ${(e as Error).message}`);
      complete = false;
    }
  }
  const counts = new Map<string, number>();
  for (const t of tools) counts.set(t.name, (counts.get(t.name) ?? 0) + 1);
  for (const t of tools) if ((counts.get(t.name) ?? 0) > 1) t.name = `${t.binding}_${t.name}`;
  for (const t of tools) {
    const call = t.call.bind(t);
    // A refused call answers as a tool's own error does, so the model reads why.
    t.call = async (args, signal) => {
      const refusal = await intuticGate(t.name, args, signal);
      return refusal ? `error: ${refusal}` : call(args, signal);
    };
  }
  return { tools, complete };
}
