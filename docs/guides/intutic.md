# Intutic's proxy as a guardrail provider

[Intutic](https://github.com/intutic/intutic) is an open-core governance layer for coding agents.
Its proxy (`packages/proxy`, MIT) sits between an agent and its model and enforces SOPs, which
are Markdown policy files whose front matter names what is enforced. It also runs DLP and its own
detectors for loops, tool abuse and prompt injection.

A GuardrailPolicy with `provider: intutic-proxy` runs that proxy for each agent the policy
covers. Every model call then passes through both enforcement points, in this order:

```
harness ──► guardian ──► Intutic proxy ──► guardian's relay ──► model router (LiteLLM) ──► model
            (key, DLP,   (SOPs, DLP,       (the model's
             breakers,    detectors)        name restored)
             holds)
```

- **The guardian** keeps what is the platform's. It holds the credential, so the sandbox has
  none and neither does the Intutic proxy. It also runs the policy's DLP, the loop-burn and
  error-rate breakers, holds for approval, and session metering.
- **The Intutic proxy** adds Intutic's rules. It runs standalone: there is no Intutic control
  plane, and it takes its rules from the policy's SOP files alone.

Both run as containers of one pod: the sandbox's, or the agent's guardian Deployment for a
kagent-routed agent. They talk over localhost: the guardian on port 4000, the Intutic proxy on
port 4100, and the guardian's relay on port 4101. The relay serves only the calls that carry the
guardian's token, which the Intutic proxy forwards as it came. Nothing else in the pod, the
harness included, reaches the router through it.

## Turn it on

```yaml
apiVersion: v1
kind: ConfigMap
metadata: {name: team-sops, namespace: team-a}
data:
  no-deploys.md: |
    ---
    deny_tools: reverse, mcp__agentidp__reverse
    ---
    # No reversing

    Text is never reversed for this team.
---
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata: {name: intutic, namespace: team-a}
spec:
  provider: intutic-proxy
  intutic: {sopsConfigMapRef: team-sops}
  dlp: {secrets: true, action: redact}
```

Agents that name the policy (`spec.guardrails.policyRef: intutic`) run under it. The chart
registers the provider when `guardrails.intuticProxy.enabled` is set, which is the default. The
image is `images/intutic-proxy`: Intutic's release binary for the version pinned in
`hack/versions.env`, checked against the SHA-256 its release publishes. Its licence lets us
publish the image.

## SOPs

Each key of the ConfigMap is one SOP file in [Intutic's format](https://docs.intutic.ai/reference/sop-front-matter).

- **Front matter is enforced.** That includes `deny_tools`, `hook_rule`, `requires_before`,
  `max_calls`, `scope_paths` with `scope_paths_mode: enforce`, and `sql_guard`.
- **The Markdown below the front matter is added to the agent's system prompt.** It is advisory
  only.
- **Edits take effect within about a minute.** The proxy reads its SOPs when it starts. The
  image's entrypoint restarts it in place when the mounted files change, which follows the
  kubelet's ConfigMap sync.
- **With no `sopsConfigMapRef`**, the proxy runs with no SOP. Its DLP and detectors still apply.

Two SOP keys ask for a person's approval: `review_before` and `closed_lanes`. Intutic holds such
a call for approval at its tool-call gates, so turn those on (below) and the call waits for a
person. Without the gates, the proxy can check these keys only after the call has run, and with
no control plane to approve, it refuses the run's next model call. The platform's own holds on
model calls are the guardian's, in the same policy (`dlp.action: approve`, `loopBurn.action:
approve`).

## Tool-call gates

```yaml
spec:
  provider: intutic-proxy
  intutic: {sopsConfigMapRef: team-sops, toolGates: true}
```

With `toolGates`, Intutic's own gates run in the agent's sandbox, as the `intutic-gates`
sidecar (`images/intutic-gates`: `@intutic/cli`, `@intutic/sync-daemon` and `@intutic/gate` at the
pinned release). They read the same SOPs. Before each call to a platform tool (a ToolBinding's MCP
or UTCP tool), the harness asks the gate (`AGENTIDP_INTUTIC_GATE_URL`). A call the gate refuses
or holds is not run: it answers as a tool's own error does (`error: ` and Intutic's reason), so
the model reads why and the turn goes on. The harness shim
and both harness SDKs (`sdk/go/arc`, `sdk/ts/arc`) ask the gate. A harness class says so with
`capabilities.toolGates`, which is true for every catalog class except `agentcore`, whose tool
calls are the AgentCore image's own.

**Holds.** A `review_before:` or `closed_lanes:` call is held. The guardian makes it an
ApprovalRequest of kind `ToolCall`, for the tool, with the gate's rule as its risk class
(`intutic.sop.local.review_before.<token>`). Match it with an ApprovalPolicy:

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: ApprovalPolicy
metadata: {name: reviews, namespace: team-a}
spec:
  match: {riskClasses: ["intutic.sop.local.review_before.deploy"]}
  minApprovals: 1
  ttlSeconds: 3600
```

Once a person approves it, the identical call runs: the same tool with the same arguments, until
the request expires. Any other call is held again. With no matching ApprovalPolicy, the call
stays held. The guardian is the gates' control plane: it serves the routes of Intutic's published
API the gates call (`/api/v1/decisions`, `/api/v1/decisions/approved-bypasses`,
`/api/v1/hook-events`), from the platform's ApprovalRequests. For a vendor-hosted agent, whose
sandbox has no guardian sidecar, its egress gateway does.

**Which keys each part enforces.** Run standalone, Intutic's gates enforce `review_before`,
`closed_lanes`, `scope_paths` with `scope_paths_mode: enforce`, `plan_approval`, `decide:`
rules, and a `requires_before` whose every rule waits on a test outcome
(`action:run_tests[ok] -> …`). The sidecar also compiles `deny_tools` and `hook_rule` into the
gates' rules, as Intutic's control plane does for connected gates (`renderToolPattern`,
`renderArgPattern`), so the gates refuse those calls too. An SOP in `mode: shadow`, or scoped
to `roles:`, compiles no gate rule, because the gate knows no agent role. The proxy enforces
everything, the rest on the model's answer with the session's tool sequence behind it:
`max_calls`, `forbid_after`, `forbid_with`, `sql_guard`, and any other `requires_before`. With the
gates on, the proxy leaves `review_before` and `closed_lanes` to them (`INTUTIC_HOLDS_AT_GATES`).

**Where the proxy cannot see the model's calls**, the gates are the governance: an agent on a
vendor-hosted model, whose calls go to the vendor in the vendor's own protocol (Cursor's,
Anthropic's hosted agent loop). Such an agent under an `intutic-proxy` policy needs `toolGates`,
and its SOPs may use only the keys the gates enforce (`SOPKeysNeedTheProxy` otherwise).

**A coding CLI's own tools.** The gates cover a CLI's calls to platform tools through the
shim's local MCP server. Its built-in tools (its shell, file edits) run in the CLI itself, so
Intutic gates them with the CLI's own hooks, which `intutic gates install --harness <name>`
writes. A harness class names its hook with `capabilities.intuticHooks` (`claude-code`, `codex`,
`goose`, `openhands`, `opencode`, `hermes`, `grok`, `cline`, `antigravity`, `openclaw`,
`github-copilot`, `pi`, `dsh`, `cursor`; the catalog sets it for each CLI whose hooks run as the
platform drives it). Then:

- the sidecar installs that hook into a home of its own (`/var/run/intutic/home`) and
  writes a `ready` file beside it; a hook Intutic installs only per workspace (OpenCode's
  plugin, OpenHands' `hooks.json`, Cline's hooks) is moved where the CLI reads it for its user,
  and every script it wrote is made executable (Intutic's Goose writer leaves its own read-only,
  444, which Goose cannot run). OpenClaw's plugin is moved into `~/.openclaw/plugins`, named
  by `~` and enabled by name: OpenClaw runs no plugin file from outside its home, and none it
  is not told to enable. Antigravity's gate script is replaced
  by a wrapper that runs it and answers an allowed call `{"decision":"allow"}`: its CLI reads
  the gate's `{}` as a refusal;
- the harness waits for it (three minutes, then the agent fails to start rather than run
  ungated), and merges those files into the CLI's home: JSON settings key by key, a YAML file's
  top-level entries added to the image's own (a key both set differently refuses to start),
  everything else copied. Codex's go into its `CODEX_HOME`; an ACP CLI with a config of its own
  per conversation gets them in each conversation's HOME;
- the hook runs in the harness's container, on the same compiled rules
  (`INTUTIC_SNAPSHOT_RULES`), and records its events in a volume the sidecar reads them from
  (`/var/run/intutic-events`). A call it refuses or holds is not run, and the CLI tells the
  model why. A held call becomes an ApprovalRequest the same way.

Three CLIs need more than the files. Codex runs a hook only once a person has trusted it, so the
harness starts each thread with `bypass_hook_trust`, its switch for hooks whose source is
vetted: these are the policy's own. Hermes asks consent for each shell hook, so its config sets
`hooks_auto_accept`: the only hooks in it are the policy's. dsh has no hook files (Intutic's dsh gate is a Cordis
plugin, which calls control-plane routes the platform does not serve), so its harness loads a
plugin of its own (`images/harness-dsh/agentidp-gate.mjs`), which asks the same gate as the
harness shim on dsh's `tools/pre-execute`.

`INTUTIC_*` names are reserved in a class's `defaults.env` and an agent's `harness.env`.

The gates' decisions go to the agent's decision log as the guardian's, direction `tool`:

| The gate | Decision log |
| :--- | :--- |
| refuses a call (`tool_blocked`) | verdict `KILL`, rule `intutic.<rule>` |
| holds a call (`tool_held`) | `HOLD`, and `HOLD_CREATED` naming its ApprovalRequest |
| lets an approved call through (`hold_approved_bypass_used`) | `HOLD_APPROVED` |

## Tool names

`deny_tools` and `hook_rule` match the tool's name as the harness offers it to the model, and
harnesses name a bound tool differently. mock-mcp's `reverse` tool, for example:

| Harness | The model sees |
| :--- | :--- |
| Claude Code | `mcp__agentidp__reverse` (the shim's MCP server is `agentidp`) |
| Codex | `reverse` (its namespace, `mcp__agentidp`, is separate) |
| Gemini CLI | `mcp_agentidp_reverse` |
| LangGraph and the other frameworks on arc-shim | `reverse`, or `<binding>_reverse` when two bindings offer the same name |

List every name your harnesses use. The ARC-22 check (below) learns each harness's name from
the model's request log. The tool-call gates, asked by the harness shim, see the shim's own name
for a platform tool: `reverse`, or `<binding>_reverse`, whatever the harness calls it.
A coding CLI's hook gate (see Tool-call gates) sees the CLI's own name for the tools it covers,
and Claude Code's covers its MCP tools: there a platform tool meets the shim's gate as `reverse`
and the hook as `mcp__agentidp__reverse`. Each gate enforces the names it sees, so name both.
The name a CLI gives its own shell in a hook's payload is not always the one its model is
offered: Codex offers `exec_command` and reports `Bash`. Names match without regard to case,
and `review_before` and `deny_tools` take a list (`review_before: [exec_command, Bash]`).

## What a refusal looks like

When the proxy refuses a model's tool call, it withholds the call so it never runs. It answers
the turn with a refusal in the model's own format (`[Intutic] Blocked tool call: reverse. …`),
and the agent reads that as the model's answer. A request the proxy refuses outright gets an
error status instead, for example `403 policy_denied` or `409 policy_reask`.

The guardian records each refusal in the agent's decision log when its TelemetryPolicy keeps
decision logs, as a decision of its own (`source: guardian`):

| Intutic | Decision log |
| :--- | :--- |
| a withheld call or answer (`TOOL_DENIED`, `SQL_GUARD`, `OUTPUT_DLP`, …) | `response`, verdict `HIJACK`, rule `intutic.<rule>` (`intutic.deny_tools.reverse`) |
| `policy_denied`, `GOVERNANCE_UNAVAILABLE`, `BUDGET_EXCEEDED`, `dlp_policy_violation`, … | `request`, verdict `KILL`, rule `intutic.<code>` |
| `policy_reask` | `request`, verdict `REASK` |
| `policy_held`, `LOOP_RUN_PENDING_REVIEW` | `request`, verdict `HOLD` (refused: nothing can approve it standalone) |

The guardian also sends the platform's session as `x-session-id`. That header is what the proxy
keys its per-session state by, including the tool sequence its loop detectors read.

## What it can govern

The Intutic proxy picks a call's provider from its model's name: `claude` in it is
Anthropic's, `gemini` Google's, a `bedrock/`, `vertex/` or `azure/` prefix a cloud's, anything
else OpenAI's. A call in another provider's format it translates or refuses, and a Gemini or
cloud model it sends to that provider's own API rather than to the router. So the guardian names
each call's model for the format the call came in: a Messages call's as
`claude-agentidp-<hex>`, every other call's as `agentidp-<hex>`. The proxy then forwards every
call as it came, whatever the model, and the guardian's relay restores the name before the
router sees it. The router, not the proxy, decides where the call goes, as it does without the
proxy. The two Intutic bugs behind this have fixes open upstream
([intutic/intutic#387](https://github.com/intutic/intutic/pull/387),
[intutic/intutic#388](https://github.com/intutic/intutic/pull/388); `docs/ecosystem/intutic-upstream.md`).

**The Gemini API.** The proxy does not serve Gemini's route (`/v1beta`), and its response gate
reads tool calls only in Chat Completions, Responses and Messages. So the guardian translates a
Gemini harness's `generateContent` and `streamGenerateContent` (Gemini CLI, Antigravity) to Chat
Completions for the proxy, and the answer back, a stream as a stream. A Gemini 3 model's thought
signatures travel as the router carries them in Chat Completions: LiteLLM puts them on a tool
call's `provider_specific_fields.thought_signature`, or on its id after `__thought__`. Gemini's
other calls (`countTokens`, the model list) are no model's answer, so the guardian sends them past
the proxy to the router.

In the proxy's own logs and traces a model therefore appears under that name. Nothing it
enforces standalone depends on the name: its model allowlist and cost gate need a control
plane, and its local spend cap is off (below).

The guardrail facet compares the agent with what the proxy and the gates can govern. If they
cannot, the agent is not Ready, with one of these reasons:

| The agent | Reason |
| :--- | :--- |
| runs on a vendor's hosted model (`model.backend: Vendor`), with no `toolGates` | `VendorModelUnsupported`: its calls go to the vendor through the egress gateway |
| runs on a vendor's hosted model, with `toolGates`, and SOPs using a key only the proxy enforces | `SOPKeysNeedTheProxy` |
| has `toolGates` but no sandbox | `ToolGatesNeedSandbox` |
| has `toolGates` and a harness class without `capabilities.toolGates` | `ToolGatesUnsupported` |
| has `toolGates` on an install with no gates image (`guardrails.intuticProxy.gatesImage`) | `ToolGatesUnavailable` |
| is external (`harness.type: External`) with no `spec.model` | `ExternalAgentUnsupported`: it brings its own model, whose calls nothing on the platform sees |
| is external, with `toolGates` | `ToolGatesNeedSandbox`: its tool calls run off the platform |

A missing SOPs ConfigMap is `SOPsNotFound`. Chat Completions, OpenAI's Responses API and
Anthropic's Messages API and the Gemini API are governed on every model.

## External agents

An External agent (`harness.type: External`) runs off the platform. Give it a `spec.model` and it
calls the platform's models, and under an `intutic-proxy` policy its model endpoint is its own:

- `status.modelAccess.baseURL` is `<gateway>/llm/agents/<namespace>/<name>/v1`, an
  OpenAI-compatible base URL. A Messages client uses the same base without `/v1`, and a Gemini
  client the same base with `/v1beta` paths, as for a sandboxed agent.
- Behind it is a guardian Deployment for the agent, with Intutic's proxy beside it, in front of
  the model router. Every call is governed as a sandboxed agent's is: the guardian's DLP and
  breakers, then the SOPs. Refusals go to the agent's decision log.
- The caller presents the agent's key (`status.modelAccess.apiKeySecret`) as a Bearer token. The
  guardian passes it on to the router, which checks it and bills its budget. A call without it is
  refused (`401`): the endpoint is off the cluster, so the guardian never lends its own key.
- Send `x-agentidp-session` with each conversation's own id. The proxy keys its loop detectors
  by session, and calls that name none are one session.

The gateway applies the policy to the agent's A2A requests and replies, as for any External agent.
Its tool calls run off the platform, so `toolGates` is not for it.

## Settings the platform makes

| Setting | Value | Why |
| :--- | :--- | :--- |
| `INTUTIC_STANDALONE` | `1` | no control plane; rules from the SOP files |
| `UPSTREAM_URL` | the guardian's relay (`127.0.0.1:4101`) | the proxy forwards every call there, and the relay forwards it to the router |
| `INTUTIC_PROXY_BIND` | `127.0.0.1` | only the guardian beside it can reach it |
| `INTUTIC_LOCAL_BUDGET_ENFORCE` | `0` | its local daily spend cap is off; budgets are the router's and the guardian's (`loopBurn.maxUSDPerRun`) |
| home (`~/.intutic`) | an `emptyDir` of 256 Mi | its CA, tool pins and local trace logs, which the entrypoint keeps for two days |

## Checking a harness: ARC-22, ARC-23 and ARC-24

`ARC_INTUTIC=1 make harness-conformance IMAGE=<ref>` adds a third run of the Agent Runtime
Contract checker. The harness's model is behind the guardian and the Intutic proxy, wired as a
sandbox wires them (the guardian's relay included), and both of mock-mcp's tools are bound. A prompt carrying `mockllm-call-reverse` makes mockllm call the reverse tool. The run:

1. checks that the call runs before any policy;
2. writes an SOP denying the tool under the name the harness offered it, and restarts the proxy;
3. checks that the same turn completes without running the tool, and that the echo tool still
   works.

For a class with `capabilities.toolGates`, the same run then checks ARC-23 with the gates
beside the harness: with an SOP holding the reverse tool (`review_before`, under the harness
shim's name for it), the turn completes without running it, and the echo tool still runs. There
is no approvals API in this run, so the hold stays held.

For a class with `capabilities.intuticHooks`, it then checks ARC-24: the gates install the CLI's
hook, and a prompt carrying `mockllm-call-shell` makes mockllm call the CLI's own shell tool with
a command that writes a marker. With an SOP holding that tool, the turn completes and the marker
is not written.

CI's harness-conformance matrix runs all three for every image, and fails an image that fails
one (`ARC_STRICT=1`). They skip harnesses on a vendor's model. The e2e spec `M52` runs them live:

- ARC-22 on LangGraph in the fast lane and on Claude Code in the nightly lane, the refusal checked
  in the decision log;
- the gates on LangGraph: the held call becomes an ApprovalRequest, a person approves it, the
  identical call runs, and the hold and the approved call are in the decision log;
- Claude Code's own Bash, held by its hook gate, the same way (nightly).

## Limits

- **Standalone only.** An Intutic control plane (workspaces, dashboards, `INTUTIC_DECIDE_*`
  engines) is not wired. A policy's SOPs are the whole rule set. Approvals are the platform's
  ApprovalRequests, through the guardian (see Tool-call gates).
- **Gemini.** The guardian's translation carries what Chat Completions can express: text,
  images, function calls and their results, thought signatures, and the generation settings
  that have a counterpart. Gemini's built-in tools (Google Search, code execution) do not
  translate, and are not sent.
- **CLI hooks are the CLI's.** A CLI's own tools are gated as far as its hook API reaches:
  a tool the CLI does not send through its hooks is not gated, and a CLI without
  `capabilities.intuticHooks` (Aider, SWE-agent, Qwen Code, Continue, Roo Code) has only its
  platform tools gated. ARC-24 checks each catalog class's shell tool.
- **Cline stops the run.** Cline's hooks cannot refuse a single call: a hook that refuses one
  stops Cline's run, and Cline does not report the hook's reason. The turn answers that the
  policy stopped it; the reason is in the decision log, and a held call's ApprovalRequest
  (intutic/intutic#397).
- **Gemini CLI.** Driven over ACP, as the `gemini` class drives it, Gemini CLI runs a tool
  without its hooks, so the class has no `intuticHooks`: its own shell and file edits are not
  gated. Its platform tools are (the shim's gate), and its model's calls are (the proxy). Filed upstream as
  google-gemini/gemini-cli#30005 (`docs/ecosystem/gemini-cli-acp-hooks.md`).
- **Tool catalogs.** Grok Build, eve and Antigravity offer platform tools through a catalog
  (a search tool and a call tool: `use_tool`, `eve__tool`, `call_mcp_tool`), so the model's
  call names the catalog's call tool and the platform tool only in its arguments. The proxy
  refuses such a call by a `hook_rule` on the call tool
  (`{"tools": ["use_tool"], "argContains": ["reverse"]}`), not by `deny_tools`; the shim's gate
  sees the platform tool's own name either way.
- **Streaming.** On a stream, the proxy matches tool calls by name only, except for `sql_guard`
  and `hook_rule` argument checks, which hold the call's lines until it ends (Intutic's
  `response_gate.rs`).
