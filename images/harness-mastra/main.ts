// harness-mastra: the Mastra catalog harness on @intutic/arc, a Mastra Agent.
//
// Each turn streams a Mastra Agent over the contextId's history and the prompt: the platform's
// model (an AI SDK OpenAI-compatible model, the turn's session header on every call) and the
// agent's bound MCP and UTCP tools as Mastra tools declared with their own JSON schema. Mastra's
// stream chunks are the turn's steps; a cancel aborts the stream. Mastra's telemetry is off
// (MASTRA_TELEMETRY_DISABLED, in the image): the sandbox has no route out.
import { Agent } from "@mastra/core/agent";
import { createTool } from "@mastra/core/tools";
import type { JSONSchema7 } from "json-schema";
import { Runtime, serve, type BoundTool, type Turn } from "@intutic/arc";
import { platformModel } from "@intutic/arc/ai-sdk";

const MAX_STEPS = 20;
const rt = Runtime.fromEnv("You are a helpful assistant built with Mastra. Answer concisely.");

function clip(v: unknown): string {
  const s = typeof v === "string" ? v : JSON.stringify(v);
  return s.length > 4000 ? `${s.slice(0, 4000)}…` : s;
}

function mastraTool(t: BoundTool, signal: AbortSignal) {
  return createTool({ id: t.name, description: t.description || t.name, inputSchema: t.parameters as JSONSchema7,
    execute: async (input) => t.call((input ?? {}) as Record<string, unknown>, signal) });
}

/** Mastra's stream chunks as the turn's steps; answers the text. */
async function follow(chunks: AsyncIterable<any>, turn: Turn): Promise<string> {
  let text = "";
  for await (const chunk of chunks) {
    const p = chunk.payload ?? {};
    if (chunk.type === "text-delta") {
      text += p.text;
      turn.emit({ kind: "text", text: p.text });
    } else if (chunk.type === "reasoning-delta") {
      turn.emit({ kind: "thinking", text: p.text });
    } else if (chunk.type === "tool-call") {
      turn.emit({ kind: "tool-use", text: p.toolName, data: { tool: p.toolName, id: p.toolCallId, input: p.args } });
    } else if (chunk.type === "tool-result") {
      turn.emit({ kind: "tool-result", text: clip(p.result), data: { tool: p.toolName, id: p.toolCallId, isError: !!p.isError } });
    } else if (chunk.type === "error") {
      throw p.error instanceof Error ? p.error : new Error(clip(p.error));
    }
  }
  return text;
}

await serve(rt, {
  name: "harness-mastra",
  description: "Mastra agent over an OpenAI-compatible chat model, multi-turn per contextId.",
  version: "0.1.0",
  skills: [{ id: "chat", name: "chat", description: "Tool-calling chat agent", tags: ["chat", "mastra"] }],
  async reply(turn) {
    const tools = Object.fromEntries((await rt.boundTools(turn.signal)).map((t) => [t.name, mastraTool(t, turn.signal)]));
    const agent = new Agent({ id: "assistant", name: "assistant", instructions: rt.systemMessage,
      model: platformModel(rt, turn.sessionID), tools });
    const messages = [...turn.history.map((h) => h.role === "user" ? { role: "user" as const, content: h.content }
      : { role: "assistant" as const, content: h.content }), { role: "user" as const, content: turn.prompt }];
    const out = await agent.stream(messages, { abortSignal: turn.signal, maxSteps: MAX_STEPS });
    return follow(out.fullStream, turn);
  },
});
