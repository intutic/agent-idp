// @intutic/arc/ai-sdk: the platform's model and the agent's bound tools for a harness built on
// the Vercel AI SDK (ai, and the frameworks on it: Mastra, the AI SDK Harness and Workflow
// agents). The model is the platform's OpenAI-compatible endpoint, every call carrying the
// turn's session header, through modelFetch (no deadline but the turn's); the tools are the
// agent's bound MCP and UTCP tools as AI SDK tools; a turn's stream becomes its steps.

import { createOpenAICompatible } from "@ai-sdk/openai-compatible";
import { dynamicTool, jsonSchema, type TextStreamPart, type ToolSet } from "ai";
import { modelFetch } from "./model.ts";
import type { Runtime } from "./runtime.ts";
import type { Turn } from "./server.ts";

/** The platform's model for a turn of sessionID: an AI SDK chat model (not the broad LanguageModel union, which frameworks type apart). */
export function platformModel(rt: Runtime, sessionID: string) {
  return createOpenAICompatible({ name: "agentidp", baseURL: rt.modelBaseURL, apiKey: rt.apiKey,
    headers: rt.modelHeaders(sessionID), fetch: modelFetch }).chatModel(rt.modelName);
}

/** The agent's bound tools as AI SDK tools, each called with the turn's abort signal. */
export async function platformTools(rt: Runtime, signal?: AbortSignal): Promise<ToolSet> {
  const tools: ToolSet = {};
  for (const t of await rt.boundTools(signal)) {
    tools[t.name] = dynamicTool({ description: t.description || t.name, inputSchema: jsonSchema(t.parameters as any),
      execute: (input, { abortSignal }) => t.call((input ?? {}) as Record<string, unknown>, abortSignal ?? signal) });
  }
  return tools;
}

/** Follows an AI SDK full stream as the turn's steps (its text as the answer streamed); answers the text. */
export async function streamSteps(stream: AsyncIterable<TextStreamPart<ToolSet>>, turn: Turn): Promise<string> {
  let text = "";
  for await (const part of stream) {
    switch (part.type) {
      case "text-delta":
        text += part.text;
        turn.emit({ kind: "text", text: part.text });
        break;
      case "reasoning-delta":
        turn.emit({ kind: "thinking", text: part.text });
        break;
      case "tool-call":
        turn.emit({ kind: "tool-use", text: part.toolName, data: { tool: part.toolName, id: part.toolCallId, input: part.input } });
        break;
      case "tool-result":
        turn.emit({ kind: "tool-result", text: clip(part.output), data: { tool: part.toolName, id: part.toolCallId } });
        break;
      case "tool-error":
        turn.emit({ kind: "tool-result", text: clip(String(part.error)), data: { tool: part.toolName, id: part.toolCallId, isError: true } });
        break;
      case "error":
        throw part.error instanceof Error ? part.error : new Error(String(part.error));
    }
  }
  return text;
}

function clip(v: unknown): string {
  const s = typeof v === "string" ? v : JSON.stringify(v);
  return s.length > 4000 ? `${s.slice(0, 4000)}…` : s;
}
