// The model is the platform's, chosen per model step so each call names its eve session: the
// harness's session model proxy (ARC_EVE_MODEL_PROXY, on localhost) maps that session to the
// platform session the turn came in on, and adds the session header. Built-in tools are off: the agent's
// tools are the platform's bindings (connections/agentidp.ts), and the platform's sandbox, not
// eve's, contains what it does.
import { createOpenAICompatible } from "@ai-sdk/openai-compatible";
import { modelFetch } from "@intutic/arc";
import { defineAgent, defineDynamic } from "eve";

const CONTEXT_WINDOW = 131072;

export default defineAgent({
  defaultTools: false,
  model: defineDynamic({
    events: {
      "step.started": (_event, ctx) => ({
        model: createOpenAICompatible({
          name: "agentidp",
          baseURL: `${process.env.ARC_EVE_MODEL_PROXY}/${encodeURIComponent(ctx.session.id)}/v1`,
          apiKey: process.env.AGENTIDP_MODEL_API_KEY || "harness-has-no-credential",
          fetch: modelFetch,
        }).chatModel(process.env.AGENTIDP_MODEL_NAME ?? ""),
        // Set here: eve otherwise looks the window up in the AI Gateway's catalog, which the sandbox cannot reach.
        modelContextWindowTokens: CONTEXT_WINDOW,
      }),
    },
  }),
});
