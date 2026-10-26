// The contract's environment (docs/spec/agent-runtime-contract.md), read once at start: the
// model the platform gives the harness, the address clients reach it at, its workspace, and each
// bound tool's TOOL_<NAME>_{URL,TOKEN,PROTOCOL,TOOLS}. The TypeScript twin of sdk/go/arc's Runtime.

import { boundTools, type BoundTool } from "./tools.ts";

/** The header a platform calls the harness with, naming the session; sent on to the model. */
export const SESSION_HEADER = "X-AgentIDP-Session";

/** One tool binding: an MCP server ("mcp") or a UTCP manual ("utcp"), its token, and the tools of it the agent may use (all when allowed is empty). */
export interface ToolBinding {
  name: string;
  url: string;
  token: string;
  protocol: string;
  allowed: string[];
}

export class Runtime {
  modelBaseURL = "";
  modelName = "";
  systemMessage = "";
  /** The address clients reach the agent at, which the card advertises. */
  a2aURL = "";
  workspace = "";
  tools: ToolBinding[] = [];
  /** When set, the bearer every A2A call (not the card) must present. */
  inboundToken = "";
  /** When positive (AGENTIDP_TURN_TIMEOUT_SECONDS), a turn that runs longer fails; zero leaves it bounded by the sandbox. */
  turnTimeoutMs = 0;
  private cache: BoundTool[] | undefined;

  /** Reads the Runtime from env; defaultSystemMessage applies when AGENTIDP_SYSTEM_MESSAGE is unset. */
  static fromEnv(defaultSystemMessage = "", env: NodeJS.ProcessEnv = process.env): Runtime {
    const rt = new Runtime();
    rt.modelBaseURL = (env.AGENTIDP_MODEL_BASE_URL ?? "").replace(/\/+$/, "");
    rt.modelName = env.AGENTIDP_MODEL_NAME ?? "";
    rt.systemMessage = env.AGENTIDP_SYSTEM_MESSAGE || defaultSystemMessage;
    rt.a2aURL = env.AGENTIDP_A2A_URL ?? "";
    rt.workspace = env.AGENTIDP_WORKSPACE ?? "";
    rt.inboundToken = env.ARC_INBOUND_TOKEN ?? "";
    const secs = Number.parseFloat(env.AGENTIDP_TURN_TIMEOUT_SECONDS ?? "");
    rt.turnTimeoutMs = Number.isFinite(secs) && secs > 0 ? secs * 1000 : 0;
    rt.tools = toolsFromEnv(env);
    return rt;
  }

  /** The model API key a client library wants: a placeholder, since the proxy in front of the model holds the credential, unless AGENTIDP_MODEL_API_KEY is set. */
  get apiKey(): string {
    return process.env.AGENTIDP_MODEL_API_KEY || "harness-has-no-credential";
  }

  /** The headers a model call carries for a session: the session header, when there is one. */
  modelHeaders(sessionID: string): Record<string, string> {
    return sessionID ? { [SESSION_HEADER]: sessionID } : {};
  }

  /**
   * Every tool the agent's bindings offer, narrowed to each binding's allowlist and named for
   * the model (prefixed with its binding only where two bindings offer the same name).
   * Discovered once; a binding that could not be reached is retried on the next call.
   */
  async boundTools(signal?: AbortSignal): Promise<BoundTool[]> {
    if (this.cache) return this.cache;
    const { tools, complete } = await boundTools(this.tools, signal);
    if (complete) this.cache = tools;
    return tools;
  }
}

const TOOL_ENV = /^TOOL_([A-Z0-9_]+)_(URL|TOKEN|PROTOCOL|TOOLS)$/;

export function toolsFromEnv(env: NodeJS.ProcessEnv): ToolBinding[] {
  const byName = new Map<string, ToolBinding>();
  for (const [key, value = ""] of Object.entries(env)) {
    const m = TOOL_ENV.exec(key);
    if (!m) continue;
    const name = m[1].toLowerCase();
    let t = byName.get(name);
    if (!t) {
      t = { name, url: "", token: "", protocol: "mcp", allowed: [] };
      byName.set(name, t);
    }
    if (m[2] === "URL") t.url = value;
    else if (m[2] === "TOKEN") t.token = value;
    else if (m[2] === "PROTOCOL") t.protocol = value.toLowerCase();
    else t.allowed = value.split(",").map((s) => s.trim()).filter(Boolean);
  }
  return [...byName.values()].sort((a, b) => a.name.localeCompare(b.name));
}
