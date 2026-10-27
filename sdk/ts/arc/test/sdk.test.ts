// Unit tests for @intutic/arc, against in-process fakes of the model, an MCP server and a UTCP
// manual: what sdk/go/arc's server_test.go and tools_test.go check for the Go SDK.
import { test } from "node:test";
import assert from "node:assert/strict";
import * as fs from "node:fs";
import * as http from "node:http";
import * as os from "node:os";
import * as path from "node:path";
import type { AddressInfo } from "node:net";
import { Runtime, chat, createApp, localMCPURL, mcpHeaderValue, sessionModelURL, toolsFromEnv, type Agent, type Turn } from "../src/index.ts";
import { turnSession } from "../src/tools.ts";

/** Serves handler on a free localhost port; answers its base URL and a close function. */
async function listen(handler: http.RequestListener): Promise<{ url: string; close: () => void }> {
  const server = http.createServer(handler);
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  return { url: `http://127.0.0.1:${(server.address() as AddressInfo).port}`, close: () => server.close() };
}

async function body(req: http.IncomingMessage): Promise<any> {
  let raw = "";
  for await (const chunk of req) raw += chunk;
  return raw ? JSON.parse(raw) : {};
}

/** A fake MCP 2026-07-28 server offering echo and reverse; it requires bearer "t". */
async function fakeMCP() {
  return listen(async (req, res) => {
    const msg = await body(req);
    res.setHeader("Content-Type", "application/json");
    if (req.headers.authorization !== "Bearer t") return void res.writeHead(401).end("{}");
    if (msg.method === "tools/list") {
      return void res.end(JSON.stringify({ jsonrpc: "2.0", id: msg.id, result: { tools: [
        { name: "echo", description: "echoes", inputSchema: { type: "object", properties: { text: { type: "string" } } } },
        { name: "reverse", description: "reverses", inputSchema: { type: "object" } }] } }));
    }
    assert.equal(req.headers["mcp-name"], msg.params.name, "a tools/call names its tool in Mcp-Name");
    res.end(JSON.stringify({ jsonrpc: "2.0", id: msg.id, result: { content: [{ type: "text", text: `echo: ${msg.params.arguments.text}` }] } }));
  });
}

test("tool bindings are read from TOOL_<NAME>_*", () => {
  const tools = toolsFromEnv({ TOOL_SEARCH_URL: "http://s", TOOL_SEARCH_TOKEN: "k", TOOL_SEARCH_TOOLS: "a, b",
    TOOL_CALC_URL: "http://c", TOOL_CALC_PROTOCOL: "UTCP", OTHER: "x" });
  assert.deepEqual(tools, [
    { name: "calc", url: "http://c", token: "", protocol: "utcp", allowed: [] },
    { name: "search", url: "http://s", token: "k", protocol: "mcp", allowed: ["a", "b"] },
  ]);
});

test("an Mcp-* header value is Base64 only when it is not plain visible ASCII", () => {
  assert.equal(mcpHeaderValue("echo"), "echo");
  assert.equal(mcpHeaderValue("café"), `=?base64?${Buffer.from("café").toString("base64")}?=`);
  assert.equal(mcpHeaderValue(" lead"), `=?base64?${Buffer.from(" lead").toString("base64")}?=`);
});

test("bound tools are narrowed to the allowlist, and named apart only where two bindings clash", async () => {
  const mcp = await fakeMCP();
  const utcp = await listen(async (req, res) => {
    res.setHeader("Content-Type", "application/json");
    if (req.method === "GET") {
      return void res.end(JSON.stringify({ tools: [{ name: "echo", description: "utcp echo", inputs: { type: "object" },
        tool_call_template: { call_template_type: "http", http_method: "POST", url: `http://${req.headers.host}/call`,
          auth: { auth_type: "api_key", var_name: "X-Key", api_key: "Key ${TOKEN}" } } }] }));
    }
    assert.equal(req.headers["x-key"], "Key u", "the token goes where the template's auth says");
    res.end(JSON.stringify({ text: `utcp: ${(await body(req)).text}` }));
  });
  try {
    const rt = new Runtime();
    rt.tools = [{ name: "a", url: `${mcp.url}/mcp`, token: "t", protocol: "mcp", allowed: ["echo"] },
      { name: "b", url: `${utcp.url}/manual`, token: "u", protocol: "utcp", allowed: [] }];
    const tools = await rt.boundTools();
    assert.deepEqual(tools.map((t) => t.name).sort(), ["a_echo", "b_echo"], "reverse is left out; the two echoes are named apart");
    const byName = Object.fromEntries(tools.map((t) => [t.name, t]));
    assert.equal(await byName.a_echo.call({ text: "hi" }), "echo: hi");
    assert.equal(await byName.b_echo.call({ text: "hi" }), "utcp: hi");
  } finally {
    mcp.close();
    utcp.close();
  }
});

test("with Intutic's gate, a tool it refuses does not run, one it allows does, and an unreachable gate refuses", async () => {
  const mcp = await fakeMCP();
  const asked: any[] = [];
  const gate = await listen(async (req, res) => {
    const q = await body(req);
    asked.push(q);
    res.setHeader("Content-Type", "application/json");
    res.end(JSON.stringify(q.tool === "reverse" ? { allowed: false, message: "[Intutic Governance] HELD: reverse" } : { allowed: true }));
  });
  const before = process.env.AGENTIDP_INTUTIC_GATE_URL;
  try {
    process.env.AGENTIDP_INTUTIC_GATE_URL = `${gate.url}/check`;
    const rt = new Runtime();
    rt.tools = [{ name: "a", url: `${mcp.url}/mcp`, token: "t", protocol: "mcp", allowed: [] }];
    const byName = Object.fromEntries((await rt.boundTools()).map((t) => [t.name, t]));
    assert.equal(await turnSession.run("s9", () => byName.reverse.call({ text: "abc" })), "error: [Intutic Governance] HELD: reverse");
    assert.equal(await byName.echo.call({ text: "hi" }), "echo: hi");
    assert.deepEqual(asked[0], { tool: "reverse", input: { text: "abc" }, session: "s9" }, "the gate is asked with the turn's session");
    process.env.AGENTIDP_INTUTIC_GATE_URL = "http://127.0.0.1:9/check";
    assert.match(await byName.echo.call({ text: "hi" }), /^error: .*could not be reached/);
  } finally {
    if (before === undefined) delete process.env.AGENTIDP_INTUTIC_GATE_URL;
    else process.env.AGENTIDP_INTUTIC_GATE_URL = before;
    mcp.close();
    gate.close();
  }
});

/** A fake chat model: calls the first offered tool once, then answers with its result. */
async function fakeModel(seen: { session?: string; rounds: number }) {
  return listen(async (req, res) => {
    const msg = await body(req);
    seen.session = String(req.headers["x-agentidp-session"] ?? "");
    seen.rounds++;
    const last = msg.messages[msg.messages.length - 1];
    const message = msg.tools?.length && last.role !== "tool"
      ? { content: null, tool_calls: [{ id: "c1", type: "function", function: { name: msg.tools[0].function.name, arguments: '{"text":"hi"}' } }] }
      : { content: `answer: ${last.content}` };
    res.setHeader("Content-Type", "application/json");
    res.end(JSON.stringify({ choices: [{ message }] }));
  });
}

test("chat carries the session header and runs the tool calls the model makes", async () => {
  const seen = { rounds: 0 } as { session?: string; rounds: number };
  const model = await fakeModel(seen);
  try {
    const rt = new Runtime();
    rt.modelBaseURL = `${model.url}/v1`;
    const tool = { name: "echo", description: "", parameters: {}, binding: "x", call: async (a: any) => `tool said ${a.text}` };
    assert.equal(await chat(rt, [{ role: "user", content: "q" }], "sess-1", [tool]), "answer: tool said hi");
    assert.equal(seen.session, "sess-1");
    assert.equal(seen.rounds, 2);
  } finally {
    model.close();
  }
});

// --- the server, through JSON-RPC ---

async function rpc(url: string, method: string, params: unknown, headers: Record<string, string> = {}): Promise<any> {
  const resp = await fetch(url, { method: "POST", headers: { "Content-Type": "application/json", ...headers },
    body: JSON.stringify({ jsonrpc: "2.0", id: "1", method, params }) });
  return resp.json();
}

function message(text: string, contextId = "ctx") {
  return { message: { kind: "message", role: "user", messageId: `m-${Math.random()}`, contextId, parts: [{ kind: "text", text }] } };
}

async function waitState(url: string, id: string, states: string[]): Promise<any> {
  for (let i = 0; i < 100; i++) {
    const task = (await rpc(url, "tasks/get", { id })).result;
    if (states.includes(task.status.state)) return task;
    await new Promise((r) => setTimeout(r, 50));
  }
  throw new Error(`task ${id} never reached ${states}`);
}

/** Starts agent on a fresh workspace (or the one given); answers its URL, the Runtime and a close function. */
async function start(agent: Agent, workspace = fs.mkdtempSync(path.join(os.tmpdir(), "arc-ts-")), token = "", modelBaseURL = "") {
  const rt = new Runtime();
  rt.workspace = workspace;
  rt.inboundToken = token;
  rt.modelBaseURL = modelBaseURL;
  const app = await createApp(rt, agent);
  const server = app.listen(0, "127.0.0.1");
  await new Promise((r) => server.once("listening", r));
  const url = `http://127.0.0.1:${(server.address() as AddressInfo).port}/`;
  rt.a2aURL = url;
  return { url, workspace, close: () => server.close() };
}

const echo: Agent = { name: "echo", description: "echoes", version: "1", async reply(t: Turn) {
  return `echo: ${t.prompt} (${t.history.length} prior)`;
} };

test("a blocking send answers one message, and the context's history reaches the next turn", async () => {
  const s = await start(echo);
  try {
    const first = (await rpc(s.url, "message/send", message("a"))).result;
    assert.equal(first.kind, "message");
    assert.equal(first.parts[0].text, "echo: a (0 prior)");
    const second = (await rpc(s.url, "message/send", message("b"))).result;
    assert.equal(second.parts[0].text, "echo: b (2 prior)");
    const v1 = await rpc(s.url, "SendMessage", { message: { messageId: "v1", role: "ROLE_USER", contextId: "other", parts: [{ text: "c" }] } });
    assert.equal(v1.result.message.parts[0].text, "echo: c (0 prior)");
  } finally {
    s.close();
  }
});

test("a send that does not wait runs a task: its steps carry their kind and sequence, then it completes", async () => {
  const s = await start({ ...echo, async reply(t) {
    t.emit({ kind: "tool-use", text: "lookup", data: { tool: "lookup" } });
    t.emit({ kind: "text", text: "first " });
    t.emit({ kind: "text", text: "second" });
    return "first second";
  } });
  try {
    const task = (await rpc(s.url, "message/send", { ...message("q"), configuration: { blocking: false } })).result;
    assert.equal(task.kind, "task");
    const done = await waitState(s.url, task.id, ["completed"]);
    assert.equal(done.artifacts[0].parts.map((p: any) => p.text).join(""), "first second");
    const step = done.history.find((m: any) => m.role === "agent" && m.metadata?.["agentidp.event"] === "tool-use");
    assert.deepEqual(step.metadata, { "agentidp.seq": 1, "agentidp.event": "tool-use" });
  } finally {
    s.close();
  }
});

test("a task cancelled mid-turn ends canceled, and its turn's signal aborts", async () => {
  let aborted = false;
  const s = await start({ ...echo, reply: (t) => new Promise((_resolve, reject) => {
    t.signal.addEventListener("abort", () => {
      aborted = true;
      reject(new Error("aborted"));
    });
  }) });
  try {
    const task = (await rpc(s.url, "message/send", { ...message("slow"), configuration: { blocking: false } })).result;
    await waitState(s.url, task.id, ["working"]);
    await rpc(s.url, "tasks/cancel", { id: task.id });
    await waitState(s.url, task.id, ["canceled"]);
    assert.ok(aborted, "the turn's signal aborted");
  } finally {
    s.close();
  }
});

test("a finished task outlives a restart, and one that was running is failed on the way back", async () => {
  let release: () => void = () => {};
  const hold = new Promise<void>((r) => (release = r));
  const first = await start({ ...echo, async reply(t) {
    if (t.prompt === "hang") await hold;
    return `echo: ${t.prompt}`;
  } });
  const done = (await rpc(first.url, "message/send", { ...message("kept"), configuration: { blocking: false } })).result;
  await waitState(first.url, done.id, ["completed"]);
  const running = (await rpc(first.url, "message/send", { ...message("hang"), configuration: { blocking: false } })).result;
  await waitState(first.url, running.id, ["working"]);
  first.close();
  const again = await start(echo, first.workspace);
  try {
    assert.equal((await rpc(again.url, "tasks/get", { id: done.id })).result.status.state, "completed");
    const failed = (await rpc(again.url, "tasks/get", { id: running.id })).result;
    assert.equal(failed.status.state, "failed");
    assert.match(failed.status.message.parts[0].text, /restarted/);
    // A resubscription to a task that has ended streams it and its final status (ARC-17).
    const resp = await fetch(again.url, { method: "POST", headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ jsonrpc: "2.0", id: "r", method: "tasks/resubscribe", params: { id: done.id } }) });
    const frames = (await resp.text()).split("\n").filter((l) => l.startsWith("data:")).map((l) => JSON.parse(l.slice(5)).result);
    assert.equal(frames[0].kind, "task");
    assert.equal(frames.at(-1).status.state, "completed");
  } finally {
    release();
    again.close();
  }
});

test("an unknown method is -32601 and a body that is not JSON is -32700", async () => {
  const s = await start(echo);
  try {
    assert.equal((await rpc(s.url, "arc/not-a-method", undefined)).error.code, -32601);
    const resp = await fetch(s.url, { method: "POST", headers: { "Content-Type": "application/json" }, body: "{not json" });
    assert.equal((await resp.json()).error.code, -32700);
  } finally {
    s.close();
  }
});

test("with an inbound token, every call but the card must present it", async () => {
  const s = await start(echo, undefined, "secret");
  try {
    assert.equal((await fetch(`${s.url}.well-known/agent-card.json`)).status, 200);
    assert.equal((await rpc(s.url, "message/send", message("a"))).error.code, -32001);
    assert.equal((await rpc(s.url, "message/send", message("a"), { Authorization: "Bearer secret" })).result.kind, "message");
  } finally {
    s.close();
  }
});

test("a model call the guardian holds shows as status steps while the task stays working", async () => {
  let held = true;
  const guardian = await listen((req, res) => {
    res.setHeader("Content-Type", "application/json");
    const holds = held ? [{ namespace: "ns", name: "ar-1", rule: "big-spend", reason: "over budget", since: "now" }] : [];
    res.end(JSON.stringify({ holds: req.url?.startsWith("/agentidp/v1/holds?session=sess-h") ? holds : [] }));
  });
  const s = await start({ ...echo, async reply() {
    await new Promise((r) => setTimeout(r, 1000));
    held = false;
    await new Promise((r) => setTimeout(r, 2500)); // past the next poll
    return "approved";
  } }, undefined, "", `${guardian.url}/v1`);
  try {
    const task = (await rpc(s.url, "message/send", { ...message("q"), configuration: { blocking: false } },
      { "X-AgentIDP-Session": "sess-h" })).result;
    const done = await waitState(s.url, task.id, ["completed"]);
    const phases = done.history.filter((m: any) => m.metadata?.["agentidp.event"] === "status")
      .map((m: any) => m.parts.find((p: any) => p.kind === "data").data["agentidp.event"].data["agentidp.approval"].phase);
    assert.deepEqual(phases, ["Pending", "Resolved"]);
  } finally {
    s.close();
    guardian.close();
  }
});

test("the local MCP server serves the bound tools, to a 2026-07-28 client and to a legacy one", async () => {
  const mcp = await fakeMCP();
  process.env.ARC_LOCAL_MCP_PORT = "0";
  try {
    const rt = new Runtime();
    rt.tools = [{ name: "a", url: `${mcp.url}/mcp`, token: "t", protocol: "mcp", allowed: ["echo"] }];
    const local = await localMCPURL(rt);
    assert.match(local, /^http:\/\/127\.0\.0\.1:\d+\/mcp$/);
    // The SDK's own client speaks 2026-07-28: the local server's tools are the bindings', no token needed.
    const through = new Runtime();
    through.tools = [{ name: "local", url: local, token: "", protocol: "mcp", allowed: [] }];
    const [echoTool] = await through.boundTools();
    assert.equal(echoTool.name, "echo");
    assert.equal(await echoTool.call({ text: "hi" }), "echo: hi");
    // A legacy client initializes first, and gets a revision it asked for.
    const init = await (await fetch(local, { method: "POST", headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "initialize", params: { protocolVersion: "2025-06-18" } }) })).json();
    assert.equal(init.result.protocolVersion, "2025-06-18");
  } finally {
    delete process.env.ARC_LOCAL_MCP_PORT;
    mcp.close();
  }
});

test("the session model proxy adds each key's session header, and moves a key when it is registered again", async () => {
  const seen = { rounds: 0 } as { session?: string; rounds: number };
  const model = await fakeModel(seen);
  process.env.ARC_MODEL_PROXY_PORT = "0";
  try {
    const rt = new Runtime();
    rt.modelBaseURL = `${model.url}/v1`;
    const url = await sessionModelURL(rt, "conv-1", "sess-a");
    assert.match(url, /^http:\/\/127\.0\.0\.1:\d+\/s\/conv-1\/v1$/);
    const ask = async () => (await fetch(`${url}/chat/completions`, { method: "POST", headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ messages: [{ role: "user", content: "q" }] }) })).json();
    assert.equal((await ask()).choices[0].message.content, "answer: q");
    assert.equal(seen.session, "sess-a");
    await sessionModelURL(rt, "conv-1", "sess-b");
    await ask();
    assert.equal(seen.session, "sess-b");
  } finally {
    delete process.env.ARC_MODEL_PROXY_PORT;
    model.close();
  }
});
