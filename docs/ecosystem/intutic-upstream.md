# Intutic upstream: two proxy fixes

Two bugs found while running Intutic's proxy (`packages/proxy`, v3.0.5) as the platform's
`intutic-proxy` guardrail provider (docs/guides/intutic.md). Each was read from the v3.0.5 source
and reproduced against our mockllm, never against a vendor. Both have fixes open upstream:

- issue 1: [intutic/intutic#387](https://github.com/intutic/intutic/pull/387), an opt-in
  `INTUTIC_UPSTREAM_WIRE=passthrough` that forwards every request in its own wire to the shared
  gateway;
- issue 2: [intutic/intutic#388](https://github.com/intutic/intutic/pull/388), the Responses
  translation both ways (a streamed Responses call to an Anthropic-format target is still
  translated as Chat Completions there, a follow-up).

The platform works around both with 3.0.5: the guardian names each call's model for the wire it
came in on, and its relay restores the name (`pkg/guardrails/intuticshim/intutic.go`,
`intuticAlias`). Once a release carries #387, the guardian sets `INTUTIC_UPSTREAM_WIRE=passthrough`
on the proxy and the naming goes. The relay stays: it keeps the router's key out of the proxy.

---

## 1. Behind a shared gateway, requests are routed by model-name heuristics

**Setup.** `UPSTREAM_URL` points at a gateway that serves every provider's wire itself
(LiteLLM: `/v1/messages`, `/v1/chat/completions` and `/v1/responses` for any model it routes),
with no provider-specific `*_UPSTREAM_URL` set. This is what `intutic start --upstream-url` and
the installed service configure.

**What happens.** `get_model_provider` (`src/proxy.rs`) picks the target from the model's name
(`claude` → Anthropic, `gemini` → Gemini, a `bedrock/`, `vertex/` or `azure/` prefix → that
cloud, otherwise OpenAI). `wire_route` then refuses or translates every request whose name
disagrees with its wire, even though the gateway behind it would have served the request as it
came:

| Request | Model name at the gateway | Result |
| :--- | :--- | :--- |
| `/v1/messages` (Claude Code) | `qwen3-coder` | `400 unsupported_route` |
| `/v1/chat/completions` | `claude-sonnet-4-5` | translated to Messages and back, although the gateway serves Chat Completions for it |
| `/v1/responses` (Codex) | `claude-sonnet-4-5` | translated to Messages, losing its input (issue 2) |
| `/v1/chat/completions` | `gemini-2.5-flash` | sent to the Gemini API (`Cloud(GoogleAi)`), which needs a Gemini key the proxy has no reason to hold, so it answers `402 no_upstream_credential` |
| `/v1/chat/completions` | `vertex/claude-opus-4-1` (a LiteLLM route name) | sent to Vertex AI directly |

**Expected.** With `UPSTREAM_URL` set and no provider-specific URL, forward every request in
the wire it arrived in, to the gateway. The gateway's model names are the gateway's own, and the
gateway already does any translation. A setting such as `INTUTIC_UPSTREAM_WIRE=passthrough`, or
an explicit `providers:` map from model name to wire in `config.yaml`, would also do.

---

## 2. A Responses request translated to Messages loses its input

`OpenAIAdapter::translate_request_to_anthropic(_, is_responses_api = true)`
(`src/protocol/openai.rs`) reads a Responses body as if it were Chat Completions under another key:

- `instructions` (Codex's system prompt) is not read;
- a string `input` is skipped (`as_array()` only);
- content parts of type `input_text` and `output_text` are skipped, because only `text` and
  `image_url` are mapped, so every user and assistant message arrives empty;
- `function_call` items (`{"type": "function_call", "call_id", "name", "arguments"}`, which
  have no `role`) become empty user messages, and `function_call_output` is matched on `role`,
  but in Responses it is the item's `type`;
- tools are read from `tools[].function`, but Responses tools are flat
  (`{"type": "function", "name", "parameters"}`), so none are sent.

**Repro.** Send Codex's first request (`instructions` plus one `input_text` message) to
`/v1/responses` with `model: claude-sonnet-4-5`. The Messages request that leaves the proxy has
no system prompt, an empty message, and no tools.

**Expected.** Map the Responses item list (`message`, `function_call` and
`function_call_output` items, with `input_text`/`output_text` parts), `instructions` and flat
tools. Alternatively, refuse Responses requests to an Anthropic-format target with
`unsupported_route`, as Messages requests to an OpenAI-format target already are.
