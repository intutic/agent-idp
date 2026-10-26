// harness-eve: Vercel's eve on @intutic/arc, its app served by `eve start` on localhost and
// driven over its session API (eve/client).
//
// The eve app (app/, built into the image) takes its model from the SDK's session model proxy,
// keyed by eve session, so every call carries the session header of the platform session that
// eve session serves; its tools are the agent's bound tools, through the SDK's local MCP
// server; its instructions are the platform's system message. Each conversation (contextId and
// session) is one eve session, recorded in the workspace, and eve's durable state is kept there
// too (WORKFLOW_LOCAL_DATA_DIR), so the conversation goes on after a restart. eve's stream is the
// turn's steps; a cancel cancels eve's turn.
import { spawn, type ChildProcess } from "node:child_process";
import { randomBytes } from "node:crypto";
import * as fs from "node:fs";
import * as path from "node:path";
import { Client } from "eve/client";
import { Runtime, localMCPURL, serve, sessionModelURL, type Turn } from "@intutic/arc";

const APP_DIR = process.env.ARC_EVE_APP ?? "/app/eve";
const EVE_PORT = Number(process.env.ARC_EVE_PORT || 3000);
const READY_MS = 120_000;
/** The bearer eve's routes require of this process (app/agent/channels/eve.ts), minted per start. */
const EVE_TOKEN = randomBytes(32).toString("hex");

const rt = Runtime.fromEnv("You are a helpful assistant built with eve. Answer concisely.");
const workspace = rt.workspace || "/workspace";
const stateDir = path.join(workspace, ".arc");
const sessionsFile = path.join(stateDir, "eve-sessions.json");

let eve: ChildProcess | undefined;
let ready: Promise<void> | undefined;

/** Starts `eve start` (again, after it has exited) and waits until it answers its health check. */
function eveReady(): Promise<void> {
  if (eve && eve.exitCode === null && ready) return ready;
  fs.mkdirSync(stateDir, { recursive: true });
  eve = spawn(path.join(APP_DIR, "node_modules", ".bin", "eve"), ["start", "--host", "127.0.0.1", "--port", String(EVE_PORT)], {
    cwd: APP_DIR, stdio: ["ignore", "inherit", "inherit"],
    env: { ...process.env, ARC_EVE_TOKEN: EVE_TOKEN, ARC_EVE_MODEL_PROXY: modelProxy, WORKFLOW_LOCAL_DATA_DIR: path.join(stateDir, "eve-workflow") },
  });
  const started = eve;
  ready = (async () => {
    const deadline = Date.now() + READY_MS;
    while (Date.now() < deadline) {
      if (started.exitCode !== null) throw new Error(`eve exited with status ${started.exitCode} before it was ready`);
      try {
        if ((await fetch(`http://127.0.0.1:${EVE_PORT}/eve/v1/health`)).ok) return;
      } catch {
        // not listening yet
      }
      await new Promise((r) => setTimeout(r, 500));
    }
    throw new Error(`eve was not ready within ${READY_MS / 1000}s`);
  })();
  return ready;
}

function readSessions(): Record<string, string> {
  try {
    return JSON.parse(fs.readFileSync(sessionsFile, "utf8"));
  } catch {
    return {};
  }
}

function saveSession(key: string, eveSession: string): void {
  const all = { ...readSessions(), [key]: eveSession };
  fs.writeFileSync(`${sessionsFile}.tmp`, JSON.stringify(all));
  fs.renameSync(`${sessionsFile}.tmp`, sessionsFile);
}

function clip(v: unknown): string {
  const s = typeof v === "string" ? v : JSON.stringify(v);
  return s.length > 4000 ? `${s.slice(0, 4000)}…` : s;
}

/** Follows the turn's eve events as its steps until the turn ends; answers its final text. */
async function follow(events: AsyncIterable<any>, turn: Turn): Promise<string> {
  let answer = "";
  for await (const ev of events) {
    const d = ev.data ?? {};
    switch (ev.type) {
      case "message.appended":
        turn.emit({ kind: "text", text: d.messageDelta });
        break;
      case "message.completed":
        answer = d.message;
        break;
      case "reasoning.appended":
        turn.emit({ kind: "thinking", text: d.reasoningDelta });
        break;
      case "actions.requested":
        for (const a of d.actions ?? []) turn.emit({ kind: "tool-use", text: a.name, data: { tool: a.name, id: a.callId, input: a.input } });
        break;
      case "action.result":
        turn.emit({ kind: "tool-result", text: clip(d.result?.output ?? d.error?.message ?? ""),
          data: { tool: d.result?.name, id: d.result?.callId, isError: d.status !== "completed" } });
        break;
      case "turn.completed":
        return answer;
      case "turn.failed":
        throw new Error(`eve: ${d.message ?? d.code ?? "the turn failed"}`);
      case "turn.cancelled":
        throw new Error("eve cancelled the turn");
      case "session.failed":
        throw new Error(`eve: the session failed: ${d.message ?? ""}`);
    }
  }
  throw new Error("eve's stream ended before the turn did");
}

// eve stops with this process.
process.on("exit", () => eve?.kill());
for (const sig of ["SIGTERM", "SIGINT"] as const) process.on(sig, () => process.exit(0));

// The proxy's base, for eve's model to name its own session in (app/agent/agent.ts): <base>/<eve session>/v1.
const modelProxy = (await sessionModelURL(rt, "", "")).replace(/\/s\/[^/]*\/.*$/, "/s");
await localMCPURL(rt, true); // eve's connection names it before a task adds any tools
void eveReady().catch((e) => console.error(`harness-eve: ${e.message}`));

await serve(rt, {
  name: "harness-eve",
  description: "Vercel's eve, its app served locally, one durable eve session per contextId, model via the platform.",
  version: "0.1.0",
  skills: [{ id: "chat", name: "chat", description: "Durable tool-calling agent", tags: ["chat", "eve"] }],
  async reply(turn) {
    await eveReady();
    const client = new Client({ host: `http://127.0.0.1:${EVE_PORT}`, headers: { Authorization: `Bearer ${EVE_TOKEN}` } });
    const key = `${turn.contextID || "stateless"}\u0000${turn.sessionID}`;
    const known = turn.contextID ? readSessions()[key] : undefined;
    // An existing session, or a new one created idle, so the proxy learns its platform session before its first model step.
    const session = known ? client.sessions.attach(known) : (await client.sessions.create()).session;
    const eveSession = session.state.sessionId;
    await sessionModelURL(rt, eveSession, turn.sessionID);
    if (!known && turn.contextID) saveSession(key, eveSession);
    const response = await session.send(turn.prompt, { signal: turn.signal });
    const cancel = () => void response.cancel().catch(() => {});
    turn.signal.addEventListener("abort", cancel, { once: true });
    try {
      return await follow(response, turn);
    } finally {
      turn.signal.removeEventListener("abort", cancel);
    }
  },
});
