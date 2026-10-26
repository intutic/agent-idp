// harness-vercelai: the Vercel AI SDK catalog harness on @intutic/arc, an AI SDK ToolLoopAgent.
//
// Each turn runs a ToolLoopAgent over the contextId's history and the prompt: the platform's
// model (OpenAI-compatible, the turn's session header on every call) and the agent's bound MCP
// and UTCP tools. Its stream is the turn's steps (text as it streams, each tool call and its
// result); a cancel aborts it.
import { Runtime, serve } from "@intutic/arc";
import { platformModel, platformTools, streamSteps } from "@intutic/arc/ai-sdk";
import { ToolLoopAgent, stepCountIs, type ModelMessage } from "ai";

const MAX_STEPS = 20;
const rt = Runtime.fromEnv("You are a helpful assistant built with the Vercel AI SDK. Answer concisely.");

await serve(rt, {
  name: "harness-vercelai",
  description: "Vercel AI SDK ToolLoopAgent over an OpenAI-compatible chat model, multi-turn per contextId.",
  version: "0.1.0",
  skills: [{ id: "chat", name: "chat", description: "Tool-calling chat agent", tags: ["chat", "vercel-ai-sdk"] }],
  async reply(turn) {
    const agent = new ToolLoopAgent({ model: platformModel(rt, turn.sessionID), instructions: rt.systemMessage,
      tools: await platformTools(rt, turn.signal), stopWhen: stepCountIs(MAX_STEPS) });
    const messages: ModelMessage[] = [...turn.history.map((h) => ({ role: h.role === "user" ? "user" as const : "assistant" as const,
      content: h.content })), { role: "user", content: turn.prompt }];
    const result = await agent.stream({ messages, abortSignal: turn.signal });
    return streamSteps(result.fullStream, turn);
  },
});
