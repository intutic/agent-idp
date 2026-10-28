# Intutic upstream: proxy and gate fixes

Bugs found while running Intutic's proxy (`packages/proxy`, v3.0.5) as the platform's
`intutic-proxy` guardrail provider, and its gates in the sandboxes (docs/guides/intutic.md). Each
was read from the v3.0.5 source and reproduced against our mockllm, never against a vendor. The
first two have fixes open upstream; the rest are filed as issues: 3
[intutic/intutic#392](https://github.com/intutic/intutic/issues/392), 4
[#393](https://github.com/intutic/intutic/issues/393) (fix:
[#399](https://github.com/intutic/intutic/pull/399)), 5
[#394](https://github.com/intutic/intutic/issues/394), 6
[#395](https://github.com/intutic/intutic/issues/395) (fix:
[#400](https://github.com/intutic/intutic/pull/400)), and two limits of the harnesses' own hooks,
Gemini CLI over ACP [#396](https://github.com/intutic/intutic/issues/396) (upstream:
[google-gemini/gemini-cli#30005](https://github.com/google-gemini/gemini-cli/issues/30005)) and
Cline's run-stopping gate [#397](https://github.com/intutic/intutic/issues/397):

- issue 1: [intutic/intutic#387](https://github.com/intutic/intutic/pull/387), an opt-in
  `INTUTIC_UPSTREAM_WIRE=passthrough` that forwards every request in its own wire to the shared
  gateway;
- issue 2: [intutic/intutic#388](https://github.com/intutic/intutic/pull/388), the Responses
  translation both ways (a streamed Responses call to an Anthropic-format target is still
  translated as Chat Completions there, a follow-up).

The platform runs 3.0.7, which leaves both as 3.0.5 had them, and works around them: the guardian names each call's model for the wire it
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

---

## 3. A streamed Chat Completions chunk the proxy writes is malformed, and late

**Where.** `packages/proxy/src/proxy.rs` at v3.0.5: `holdback_flush_bytes` (output DLP's held
text), `arg_flush_bytes` (a tool call's held arguments, `ArgHoldback`), and the judge and decide
notes (`intutic-judge-gov`, `intutic-decide`).

**Effect.** Two faults, on any streamed Chat Completions turn with output DLP on (the default):

- Each chunk the proxy writes has no `created` or `model`, and an `id` of its own or none, where
  the stream's chunks carry the upstream's. The OpenAI chunk schema requires all three: Grok
  Build fails the turn (`missing field created`, then `missing field id`). A refusal answered
  whole (`chatcmpl-intutic-cmd`) lacks `created` and `model` the same way, and the OpenAI
  clients pydantic-ai and Microsoft Agent Framework use reject it ("Invalid response from openai
  chat completions endpoint").
- A tool call's arguments, held per block and blanked in the chunks they came in, are flushed
  only at `[DONE]` for Chat Completions: after the chunk whose `finish_reason` is `tool_calls`.
  (Anthropic streams flush before `content_block_stop`, as they should.) A client that assembles
  its calls when the choice finishes gets them without arguments: Goose runs its shell tool on
  `{}` ("missing field `command`") and its MCP tools on empty input.

**Repro.** A streamed `/v1/chat/completions` turn whose model calls a tool: the proxy's output is
the call's name chunk, the `finish_reason: tool_calls` chunk, then
`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"…"},"index":0}]},…}],"object":"chat.completion.chunk"}`,
then `[DONE]`.

**Expected.** A chunk the proxy writes carries the stream's `id`, `created` and `model` (read
from its upstream chunks, or the request's model before the first one), and a block's held
arguments are flushed before the chunk that finishes its choice, as they are before
`content_block_stop`.

The platform's guardian, in front of the proxy, does both until a release does
(`pkg/guardrails/intuticshim/chunks.go`).

---

## 4. Goose's hook script is not executable

**Where.** `services/sync-daemon/src/harness/gooseHooks.ts` and `gooseHardener.ts`: the plugin's
`hooks/hooks.json` runs `intutic-check.sh` by its path, and the hardener then sets every plugin
file to mode 444.

**Effect.** Goose runs the command through `sh -c '<path>'`, which fails with exit 126
(permission denied). With `on_failure: block`, Goose then refuses every tool call ("policy hook
`intutic-governance` could not complete").

**Expected.** The script keeps its execute bits (555), or `hooks.json` runs it as
`bash '<path>'`.

The platform's gates sidecar makes every script `gates install` writes executable
(`images/intutic-gates/agentidp-gates.mjs`, `executableScripts`).

---

## 5. Antigravity's CLI refuses every call the gate allows

**Where.** `services/sync-daemon/src/harness/antigravityCliHooks.ts`: on an allowed call the gate
prints `{}`, which its notes read, from Antigravity 2.21.1's `language_server`, as no decision.

**Effect.** Antigravity CLI 1.4.7 (`antigravity -p`, `--output-format stream-json`) reads `{}`
as a denial: every tool call fails with "tool call denied by pre-tool hook", the platform's MCP
tools included, under any policy.

**Repro.** `~/.gemini/config/hooks.json` with one `PreToolUse` command hook that prints `{}`;
`antigravity -p "<a prompt that runs a command>" --dangerously-skip-permissions`: the call is
denied. The same hook printing `{"decision":"allow"}` lets it run.

**Expected.** The gate prints `{"decision":"allow"}` for an allowed call under the CLI, or reads
the CLI's version to choose.

The platform's gates sidecar puts a wrapper in the gate script's place, which runs the gate and
answers an empty decision as `allow` (`images/intutic-gates/agentidp-gates.mjs`,
`antigravityAllowDecision`).

---

## 6. OpenClaw never runs the plugin gate

**Where.** `services/sync-daemon/src/harness/openclawHooks.ts`: it lists
`~/.intutic/hooks/openclaw/intutic-governance.cjs` in `plugins.load.paths` and, by its notes,
relies on a configured-path plugin being enabled unless a non-empty `plugins.allow` leaves it out.

**Effect.** OpenClaw 2026.10.7 lists the plugin as enabled (`openclaw plugins list`) but never
registers it: no `before_tool_call` handler runs, and every tool call runs ungated. It also
fails the file's safety check ("installed plugin index could not hash … validation"), the file
being outside OpenClaw's home.

**Repro.** The writer's `openclaw.json`, an SOP holding `exec`, and
`openclaw agent --local -m "<a prompt that runs a command>"`: the command runs. With
`plugins.entries["intutic-governance"].enabled: true` added, the plugin registers and holds the
call.

**Expected.** The writer enables its plugin by name (`plugins.entries.<id>.enabled`), and puts
the file within `~/.openclaw` (for example `~/.openclaw/plugins/`).

The platform's gates sidecar does both (`images/intutic-gates/agentidp-gates.mjs`,
`homeOpenclawPlugin`).

**Fix.** [#400](https://github.com/intutic/intutic/pull/400) enables the plugin by name. The
file's location turned out not to matter in a plain home: OpenClaw registers it from
`~/.intutic/hooks/openclaw/` once it is enabled. The safety check fails only in our sandbox, where
the harness copies `~/.openclaw` into the CLI's own home and the plugin's absolute path points
outside it. So once a release carries #400, the sidecar keeps moving the file and naming it by
`~`, and stops writing the entry.
