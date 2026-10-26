// An MCP server on localhost that serves every tool the agent's bindings offer — MCP and UTCP
// alike, narrowed to TOOL_<NAME>_TOOLS, each call presenting its binding's token — for a
// framework that speaks MCP but not UTCP, or cannot be told how to present a token (eve's
// connections, an ACP CLI's mcpServers). It answers MCP 2026-07-28 (stateless) and the legacy
// revisions a client that initializes speaks. The TypeScript twin of arc_shim's local_mcp_url.

import * as http from "node:http";
import type { AddressInfo } from "node:net";
import type { Runtime } from "./runtime.ts";
import { MCP_PROTOCOL_VERSION } from "./tools.ts";

export const MCP_LEGACY_PROTOCOL_VERSION = "2025-11-25";
const LEGACY_VERSIONS = ["2025-11-25", "2025-06-18", "2025-03-26"];
const META_VERSION = "io.modelcontextprotocol/protocolVersion";
const SERVER_INFO = { name: "arc-ts-tools", version: "0.1.0" };

let started: Promise<string> | undefined;

function decodeHeaderValue(v: string): string {
  if (v.startsWith("=?base64?") && v.endsWith("?=")) {
    try {
      return Buffer.from(v.slice("=?base64?".length, -2), "base64").toString("utf8");
    } catch {
      return v;
    }
  }
  return v;
}

/**
 * The local MCP server's URL, started on first use on 127.0.0.1 only (nothing outside the
 * sandbox pod reaches it) and on ARC_LOCAL_MCP_PORT (4011), so the URL is the same after a
 * restart. "" when the agent has no tool bindings, unless always (a framework whose config must
 * name a server).
 */
export function localMCPURL(rt: Runtime, always = false): Promise<string> {
  if (!rt.tools.length && !always) return Promise.resolve("");
  started ??= listen(rt, Number(process.env.ARC_LOCAL_MCP_PORT || 4011));
  return started;
}

function listen(rt: Runtime, port: number): Promise<string> {
  const server = http.createServer((req, res) => void handle(rt, req, res));
  return new Promise((resolve, reject) => {
    server.once("error", (e: NodeJS.ErrnoException) => {
      if (e.code !== "EADDRINUSE" || port === 0) return reject(e);
      console.error(`arc: the local MCP server cannot listen on ${port} (in use); a saved MCP URL will not outlive a restart`);
      resolve(listen(rt, 0));
    });
    server.listen(port, "127.0.0.1", () => {
      server.unref(); // it serves the harness, and never keeps a process alive on its own
      resolve(`http://127.0.0.1:${(server.address() as AddressInfo).port}/mcp`);
    });
  });
}

async function handle(rt: Runtime, req: http.IncomingMessage, res: http.ServerResponse): Promise<void> {
  const send = (body: unknown, status = 200) => {
    const raw = JSON.stringify(body);
    res.writeHead(status, { "Content-Type": "application/json", "Content-Length": Buffer.byteLength(raw) }).end(raw);
  };
  if (req.method !== "POST") {
    // Streamable HTTP: a client may open a server-to-client stream with GET; a server that
    // offers none answers 405, which clients take as "no stream".
    res.writeHead(405, { Allow: "POST", "Content-Length": 0 }).end();
    return;
  }
  let msg: any;
  try {
    let raw = "";
    for await (const chunk of req) raw += chunk;
    msg = raw ? JSON.parse(raw) : {};
  } catch {
    return send({ jsonrpc: "2.0", id: null, error: { code: -32700, message: "parse error" } });
  }
  const { method = "", id } = msg;
  const params = msg.params ?? {};
  const version = params._meta?.[META_VERSION];
  const modern = typeof version === "string";
  if (id === undefined || id === null) {
    res.writeHead(202).end(); // a notification (notifications/initialized): no reply
    return;
  }
  if (modern) {
    const problem = modernProblem(req, method, params, version);
    if (problem) return send({ jsonrpc: "2.0", id, error: problem.error }, problem.status);
  }
  let result: Record<string, unknown>;
  if (method === "initialize" && !modern) {
    const asked = params.protocolVersion;
    result = { protocolVersion: LEGACY_VERSIONS.includes(asked) ? asked : MCP_LEGACY_PROTOCOL_VERSION,
      capabilities: { tools: {} }, serverInfo: SERVER_INFO };
  } else if (method === "server/discover" && modern) {
    result = { supportedVersions: [MCP_PROTOCOL_VERSION, ...LEGACY_VERSIONS], capabilities: { tools: {} },
      _meta: { "io.modelcontextprotocol/serverInfo": SERVER_INFO } };
  } else if (method === "tools/list") {
    const tools = await rt.boundTools();
    result = { tools: tools.map((t) => ({ name: t.name, description: t.description, inputSchema: t.parameters })) };
  } else if (method === "tools/call") {
    const tool = (await rt.boundTools()).find((t) => t.name === params.name);
    if (!tool) return send({ jsonrpc: "2.0", id, error: { code: -32602, message: `unknown tool "${params.name}"` } });
    let text: string;
    let isError = false;
    try {
      text = await tool.call(params.arguments ?? {});
    } catch (e) {
      // the calling agent sees the failure as the tool's result
      text = (e as Error).message;
      isError = true;
    }
    result = { content: [{ type: "text", text }], isError };
  } else if (method === "ping" && !modern) {
    result = {};
  } else {
    return send({ jsonrpc: "2.0", id, error: { code: -32601, message: `method not found: ${method}` } }, modern ? 404 : 200);
  }
  if (modern) {
    result.resultType = "complete";
    if (method === "server/discover" || method === "tools/list") {
      // The caching hints these results MUST carry: the list is this agent's bindings, private to it, never fresh past the call.
      result.ttlMs = 0;
      result.cacheScope = "private";
    }
  }
  send({ jsonrpc: "2.0", id, result });
}

/** The 2026-07-28 header and version checks. */
function modernProblem(req: http.IncomingMessage, method: string, params: any, version: string) {
  if (req.headers["mcp-protocol-version"] !== version) return { status: 400, error: { code: -32020, message: "Header mismatch: MCP-Protocol-Version" } };
  if (version !== MCP_PROTOCOL_VERSION) {
    return { status: 400, error: { code: -32022, message: "Unsupported protocol version",
      data: { supported: [MCP_PROTOCOL_VERSION, ...LEGACY_VERSIONS], requested: version } } };
  }
  if (req.headers["mcp-method"] !== method) return { status: 400, error: { code: -32020, message: "Header mismatch: Mcp-Method" } };
  if (method === "tools/call" && decodeHeaderValue(String(req.headers["mcp-name"] ?? "")) !== params.name) {
    return { status: 400, error: { code: -32020, message: "Header mismatch: Mcp-Name" } };
  }
  return undefined;
}
