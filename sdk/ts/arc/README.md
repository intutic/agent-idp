# @intutic/arc

A TypeScript SDK for writing a harness to the Agent Runtime Contract
([docs/spec/agent-runtime-contract.md](../../../docs/spec/agent-runtime-contract.md)), the twin of
[`sdk/go/arc`](../../go/arc). Node 24.

```ts
import { Runtime, chat, serve } from "@intutic/arc";

const rt = Runtime.fromEnv("You are a helpful assistant.");
await serve(rt, {
  name: "my-harness", description: "…", version: "1.0.0",
  async reply(turn) {
    const messages = [{ role: "system", content: rt.systemMessage }, ...turn.history, { role: "user", content: turn.prompt }];
    return chat(rt, messages, turn.sessionID, await rt.boundTools(turn.signal), turn.signal);
  },
});
```

`serve` answers A2A v1.0 and v0.3 JSON-RPC on one endpoint (`ARC_PORT`, default 8080), runs every non-blocking
send and stream as a task kept in the workspace (`AGENTIDP_WORKSPACE`), and requires `ARC_INBOUND_TOKEN` as a
bearer when it is set. A turn has its conversation's `history`, its `sessionID`, a `signal` that aborts on cancel
or the turn timeout, and `emit` for its steps. The model is `chat` or `modelFetch`; the tools are
`rt.boundTools()`, `localMCPURL` (every binding over MCP on localhost) or, for the Vercel AI SDK,
`@intutic/arc/ai-sdk`. `sessionModelURL` gives a conversation a model URL that adds its session header.

```sh
npm ci && npm run typecheck && npm test   # make test-images runs these
```

The catalog's TypeScript harnesses (`images/harness-{vercelai,mastra,aisdkworkflow,aisdkharness,eve}`) are built on
it, `FROM images/harness-ts-base`. `examples/chat.ts` is the smallest harness.
