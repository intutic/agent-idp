// @intutic/arc: write a harness to the Agent Runtime Contract (docs/spec/agent-runtime-contract.md)
// in TypeScript. A harness supplies an Agent (its card fields and a reply function) and calls
// serve. The SDK reads the contract's environment, serves the card and A2A JSON-RPC (v1.0 and
// v0.3 on one endpoint) with tasks kept in the workspace, keeps each contextId's conversation,
// and gives the agent the platform's model (chat, modelFetch, with the session header) and its
// bound MCP and UTCP tools (Runtime.boundTools). The TypeScript twin of sdk/go/arc.

export { Runtime, SESSION_HEADER, toolsFromEnv, type ToolBinding } from "./runtime.ts";
export { GATE_URL_ENV, MCP_PROTOCOL_VERSION, boundTools, intuticGate, mcpHeaderValue, type BoundTool } from "./tools.ts";
export { HOLDS_PATH, MAX_TOOL_ROUNDS, chat, holds, modelFetch, type ChatMessage, type Hold, type ToolCall } from "./model.ts";
export { WorkspaceTaskStore, KEEP_TASKS } from "./taskstore.ts";
export { MCP_LEGACY_PROTOCOL_VERSION, localMCPURL } from "./localmcp.ts";
export { sessionModelURL } from "./modelproxy.ts";
export { HOLD_POLL_MS, createApp, serve, type Agent, type Event, type EventKind, type Reply, type Turn } from "./server.ts";
