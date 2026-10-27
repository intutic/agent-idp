# Intutic's proxy as a guardrail provider

[Intutic](https://github.com/intutic/intutic) is an open-core governance layer for coding agents.
Its proxy (`packages/proxy`, MIT) sits between an agent and its model and enforces SOPs, which
are Markdown policy files whose front matter names what is enforced. It also runs DLP and its own
detectors for loops, tool abuse and prompt injection.

A GuardrailPolicy with `provider: intutic-proxy` runs that proxy for each agent the policy
covers. Every model call then passes through both enforcement points, in this order:

```
harness ──► guardian ──► Intutic proxy ──► model router (LiteLLM) ──► model
            (key, DLP,   (SOPs, DLP,
             breakers,    detectors)
             holds)
```

- **The guardian** keeps what is the platform's. It holds the credential, so the sandbox has
  none and neither does the Intutic proxy. It also runs the policy's DLP, the loop-burn and
  error-rate breakers, holds for approval, and session metering.
- **The Intutic proxy** adds Intutic's rules. It runs standalone: there is no Intutic control
  plane, and it takes its rules from the policy's SOP files alone.

Both run as containers of one pod: the sandbox's, or the agent's guardian Deployment for a
kagent-routed agent. They talk over localhost: the guardian on port 4000, the Intutic proxy on
port 4100.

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

Two SOP keys need an Intutic control plane, so here they refuse instead of holding:

- `review_before` (a person's approval);
- `closed_lanes`.

The platform's own holds are the guardian's, in the same policy (`dlp.action: approve`,
`loopBurn.action: approve`).

### Tool names

`deny_tools` and `hook_rule` match the tool's name as the harness offers it to the model, and
harnesses name a bound tool differently. mock-mcp's `reverse` tool, for example:

| Harness | The model sees |
| :--- | :--- |
| Claude Code | `mcp__agentidp__reverse` (the shim's MCP server is `agentidp`) |
| Codex | `reverse` (its namespace, `mcp__agentidp`, is separate) |
| LangGraph and the other frameworks on arc-shim | `reverse`, or `<binding>_reverse` when two bindings offer the same name |

List every name your harnesses use. The ARC-22 check (below) learns each harness's name from
the model's request log.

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

The proxy chooses the model API from the model's name, and it does not serve every API. The
guardrail facet compares the agent's harness class (`capabilities.modelAPI`) with the agent's
model. If the proxy cannot govern the calls, the agent is not Ready, with one of these reasons:

| The class calls | Governed when | Otherwise |
| :--- | :--- | :--- |
| Chat Completions (`openai`, the default) | always | — |
| OpenAI's Responses API (`responses`: Codex) | the model's name does not contain `claude` | `ModelAPIUnsupported`: Intutic 3.0.5 translates such a call to Messages and drops its input |
| Anthropic's Messages API (`anthropic`: Claude Code, dsh) | the model's name contains `claude` | `ModelAPIUnsupported`: the proxy answers `unsupported_route` for any other model |
| the Gemini API (`gemini`: Gemini CLI, Antigravity) | never | `ModelAPIUnsupported`: the proxy does not serve `/v1beta` |
| a vendor's hosted model (`model.backend: Vendor`) | never | `VendorModelUnsupported`: its calls go to the vendor through the egress gateway |

A missing SOPs ConfigMap is `SOPsNotFound`. An external agent (`harness.type: External`), whose model
calls run off the platform, is `ExternalAgentUnsupported`; the gateway applies provider `intutic`
to its requests and replies instead.

Name the router's model for a Messages harness so the name contains `claude`
(`claude-sonnet-5-5`, or an alias such as `claude-mockllm`). The proxy reads only the name; the
router decides where the call goes.

## Settings the platform makes

| Setting | Value | Why |
| :--- | :--- | :--- |
| `INTUTIC_STANDALONE` | `1` | no control plane; rules from the SOP files |
| `UPSTREAM_URL` | the model router | the proxy forwards every provider's calls there |
| `INTUTIC_PROXY_BIND` | `127.0.0.1` | only the guardian beside it can reach it |
| `INTUTIC_LOCAL_BUDGET_ENFORCE` | `0` | its local daily spend cap is off; budgets are the router's and the guardian's (`loopBurn.maxUSDPerRun`) |
| home (`~/.intutic`) | an `emptyDir` of 256 Mi | its CA, tool pins and local trace logs, which the entrypoint keeps for two days |

## Checking a harness: ARC-22

`ARC_INTUTIC=1 make harness-conformance IMAGE=<ref>` adds a third run of the Agent Runtime
Contract checker. The harness's model is behind the Intutic proxy, and both of mock-mcp's tools
are bound. A prompt carrying `mockllm-call-reverse` makes mockllm call the reverse tool. The run:

1. checks that the call runs before any policy;
2. writes an SOP denying the tool under the name the harness offered it, and restarts the proxy;
3. checks that the same turn completes without running the tool, and that the echo tool still
   works.

CI's harness-conformance matrix runs it for every image. It skips harnesses on the Gemini API
and harnesses on a vendor's model. The e2e spec `M52` runs it live: LangGraph in the fast lane,
Claude Code in the nightly lane. The refusal is checked in the decision log.

## Limits

- **Standalone only.** An Intutic control plane (workspaces, dashboards, approvals,
  `INTUTIC_DECIDE_*` engines) is not wired. A policy's SOPs are the whole rule set.
- **Gemini.** The Gemini API's own route is not governed (see the table above), and Intutic's
  response gate does not read Gemini's `functionCall` parts.
- **Streaming.** On a stream, the proxy matches tool calls by name only, except for `sql_guard`
  and `hook_rule` argument checks, which hold the call's lines until it ends (Intutic's
  `response_gate.rs`).
