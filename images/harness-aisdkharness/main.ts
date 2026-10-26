// harness-aisdkharness: the AI SDK Harness catalog harness on @intutic/arc, a HarnessAgent over
// the AI SDK's generic ACP adapter (@ai-sdk/harness-acp), driving the ACP CLI in the image
// (OpenCode; ARC_HARNESS_ACP_* name another).
//
// Each conversation is one harness session on this container (local-sandbox.ts), its bridge on a
// port of its own. The bridge's bootstrap (its own packages) is applied when the image is built
// (`main.ts --prepare`), under the image's HOME, so a sandbox installs nothing at run time. The
// CLI's model is the platform's, through the SDK's session model proxy (a URL per conversation,
// in the conversation's OpenCode config, so every call carries the session header), and the
// agent's bound MCP and UTCP tools reach it through the SDK's local MCP server, named in the same
// config. The agent's stream is the turn's steps; a cancel aborts it.
import { createHash } from "node:crypto";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { HarnessAgent, type HarnessAgentSession } from "@ai-sdk/harness/agent";
import { createACP } from "@ai-sdk/harness-acp";
import { Runtime, localMCPURL, serve, sessionModelURL } from "@intutic/arc";
import { streamSteps } from "@intutic/arc/ai-sdk";
import { localSandboxSession } from "./local-sandbox.ts";

const EXECUTABLE = process.env.ARC_HARNESS_ACP_EXECUTABLE ?? "opencode";
const ARGS = (process.env.ARC_HARNESS_ACP_ARGS ?? "acp").split(" ").filter(Boolean);
/** Where the bridge's bootstrap lives: the image's HOME, where `--prepare` applied it. */
const HARNESS_HOME = process.env.ARC_HARNESS_HOME ?? os.homedir();
const rt = Runtime.fromEnv("You are a software engineering agent. Work in the current directory and answer briefly.");
const workspace = rt.workspace || "/workspace";

/** A conversation's own port for its bridge, the same in every process: 20000-39999. */
function bridgePort(key: string): number {
  return 20000 + (createHash("sha256").update(key).digest().readUInt32BE(0) % 20000);
}

/**
 * The harness for a bridge on port. Its settings are the same for every conversation (the
 * bootstrap's identity is a hash of them): what differs per conversation reaches the CLI through
 * the environment the bridge is started with (local-sandbox.ts), which the bridge passes on.
 */
function harness(port: number) {
  return createACP({
    harnessId: "acp-opencode", port,
    // The CLI is in the image: "installing" it links it where the bridge runs it from.
    source: { type: "install-command", command: `mkdir -p "$HOME/.local/bin" && ln -sf "$(command -v ${EXECUTABLE})" "$HOME/.local/bin/${EXECUTABLE}"` },
    executable: EXECUTABLE, args: ARGS,
    env: { OPENCODE_DISABLE_AUTOUPDATE: "true", OPENCODE_DISABLE_LSP_DOWNLOAD: "true" },
    // The model is the CLI config's (the platform's); the HarnessAgent names none, so this maps nothing.
    modelMapping: { type: "session-model", path: "modelId" },
  });
}

/** OpenCode's config for a conversation: the platform's model at its model URL, the bound tools at the local MCP server. */
function openCodeConfig(baseURL: string, mcpURL: string): string {
  return JSON.stringify({
    ...(mcpURL ? { mcp: { agentidp: { type: "remote", url: mcpURL, enabled: true } } } : {}),
    $schema: "https://opencode.ai/config.json",
    provider: { agentidp: { npm: "@ai-sdk/openai-compatible", name: "Agent-IDP", options: { baseURL, apiKey: rt.apiKey },
      models: { [rt.modelName]: { name: rt.modelName, tool_call: true } } } },
    model: `agentidp/${rt.modelName}`, small_model: `agentidp/${rt.modelName}`,
    autoupdate: false, share: "disabled", permission: { edit: "allow", bash: "allow", webfetch: "allow" },
  });
}

/** Applies the bridge's bootstrap under HARNESS_HOME, as the image build does. */
async function prepare(): Promise<void> {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "harness-prepare-"));
  const agent = new HarnessAgent({ harness: harness(bridgePort("prepare")) });
  await agent.createSession({ sessionId: "prepare", sandboxSession: localSandboxSession("prepare", dir, HARNESS_HOME, 0, {}) });
  console.log(`harness-aisdkharness: the bridge's bootstrap is in ${HARNESS_HOME}`);
}

/** Each conversation's agent and its harness session (a session belongs to the agent that made it). */
const conversations = new Map<string, { agent: HarnessAgent<any, any>; session: HarnessAgentSession }>();

async function conversation(contextID: string, sessionID: string, signal: AbortSignal) {
  const key = `${contextID || "stateless"}\u0000${sessionID}`;
  const id = createHash("sha256").update(key).digest("hex").slice(0, 32);
  // Registered every turn: the conversation's model URL carries this turn's session header.
  const modelURL = await sessionModelURL(rt, id, sessionID);
  const known = conversations.get(key);
  if (known) return known;
  const cwd = path.join(workspace, contextID || "stateless");
  const configFile = path.join(cwd, ".arc", `opencode-${id}.json`);
  fs.mkdirSync(path.dirname(configFile), { recursive: true });
  fs.writeFileSync(configFile, openCodeConfig(modelURL, await localMCPURL(rt)));
  const port = bridgePort(key);
  const agent = new HarnessAgent({ harness: harness(port), instructions: rt.systemMessage });
  const sandbox = localSandboxSession(id, cwd, HARNESS_HOME, port, { OPENCODE_CONFIG: configFile });
  const session = await agent.createSession({ sessionId: id, sandboxSession: sandbox, abortSignal: signal });
  const made = { agent, session };
  conversations.set(key, made);
  return made;
}

if (process.argv.includes("--prepare")) {
  await prepare();
  process.exit(0); // and the bridge the session started with it
}
await serve(rt, {
  name: "harness-aisdkharness",
  description: "AI SDK HarnessAgent over an ACP CLI (OpenCode) in the image, one harness session per contextId, model via the platform.",
  version: "0.1.0",
  skills: [{ id: "code", name: "code", description: "Agentic coding in the workspace", tags: ["code", "ai-sdk-harness"] }],
  async reply(turn) {
    const { agent, session } = await conversation(turn.contextID, turn.sessionID, turn.signal);
    const result = await agent.stream({ session, prompt: turn.prompt, abortSignal: turn.signal });
    return streamSteps(result.fullStream, turn);
  },
});
