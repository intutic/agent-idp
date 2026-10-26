// A chat agent on @intutic/arc: the platform's model answers, with the agent's bound tools
// offered to it. What sdk/go/arc's harness-echo is for Go, and the SDK's own conformance target:
//   node examples/chat.ts   (AGENTIDP_MODEL_BASE_URL, AGENTIDP_A2A_URL, TOOL_* from the platform)
import { Runtime, chat, serve } from "../src/index.ts";

const rt = Runtime.fromEnv("You are a helpful assistant. Answer concisely.");

await serve(rt, {
  name: "arc-ts-chat",
  description: "A chat agent on the TypeScript ARC SDK, with the agent's bound tools.",
  version: "0.1.0",
  skills: [{ id: "chat", name: "chat", description: "Chat completion", tags: ["chat"] }],
  async reply(turn) {
    const messages = [{ role: "system", content: rt.systemMessage }, ...turn.history, { role: "user", content: turn.prompt }];
    return chat(rt, messages, turn.sessionID, await rt.boundTools(turn.signal), turn.signal);
  },
});
