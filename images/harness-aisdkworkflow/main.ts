// harness-aisdkworkflow: the AI SDK Workflow catalog harness on @intutic/arc, a WorkflowAgent.
//
// Each turn streams a WorkflowAgent over the contextId's history and the prompt: the platform's
// model (OpenAI-compatible, the turn's session header on every call) and the agent's bound MCP
// and UTCP tools. It runs in the harness's process, outside a workflow run: the turn's durability
// is the platform's task (kept in the workspace, answered after a restart), not a Workflow
// world's. Its tool executions are the turn's steps; a cancel aborts it.
import { Runtime, serve } from "@intutic/arc";
import { platformModel, platformTools } from "@intutic/arc/ai-sdk";
import { WorkflowAgent } from "@ai-sdk/workflow";
import type { ModelMessage } from "ai";

const rt = Runtime.fromEnv("You are a helpful assistant built with the AI SDK's WorkflowAgent. Answer concisely.");

function clip(v: unknown): string {
  const s = typeof v === "string" ? v : JSON.stringify(v);
  return s.length > 4000 ? `${s.slice(0, 4000)}…` : s;
}

/** The text of the conversation's last assistant message. */
function lastText(messages: ModelMessage[]): string {
  for (let i = messages.length - 1; i >= 0; i--) {
    const m = messages[i];
    if (m.role !== "assistant") continue;
    if (typeof m.content === "string") return m.content;
    return m.content.map((p) => (p.type === "text" ? p.text : "")).join("");
  }
  return "";
}

await serve(rt, {
  name: "harness-aisdkworkflow",
  description: "AI SDK WorkflowAgent over an OpenAI-compatible chat model, multi-turn per contextId.",
  version: "0.1.0",
  skills: [{ id: "chat", name: "chat", description: "Tool-calling agent", tags: ["chat", "ai-sdk-workflow"] }],
  async reply(turn) {
    const agent = new WorkflowAgent({
      model: platformModel(rt, turn.sessionID),
      tools: await platformTools(rt, turn.signal),
      system: rt.systemMessage,
      onToolExecutionStart: (e) => turn.emit({ kind: "tool-use", text: e.toolCall.toolName,
        data: { tool: e.toolCall.toolName, id: e.toolCall.toolCallId, input: e.toolCall.input } }),
      onToolExecutionEnd: (e) => turn.emit({ kind: "tool-result", text: clip(e.success ? e.output : String(e.error)),
        data: { tool: e.toolCall.toolName, id: e.toolCall.toolCallId, isError: !e.success } }),
    });
    const messages: ModelMessage[] = [...turn.history.map((h) => h.role === "user" ? { role: "user" as const, content: h.content }
      : { role: "assistant" as const, content: h.content }), { role: "user", content: turn.prompt }];
    const result = await agent.stream({ messages, abortSignal: turn.signal });
    return lastText(result.messages);
  },
});
