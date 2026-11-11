# Agent Runtime Contract

**Version:** 0.6.1 (draft) · **Status:** proposed for community review · **Checked by:** `cmd/agent-conformance`, `pkg/harness/conformance`

This document specifies the contract between an agent platform and the process that runs an agent (the *harness*). It is the Kubernetes Container Runtime Interface idea applied to agents: a platform that speaks this contract can run any conforming harness — a framework wrapper, a coding agent, a bespoke image — without adapter code per harness, and a harness author targets one contract instead of each platform.

Agent-IDP implements the platform side. Its first-party reference harnesses (`images/harness-echo`, Go, on the Go SDK `sdk/go/arc`; `images/harness-chat`, Python, on `images/arc-shim`) implement the harness side, and kagent-routed agents conform through kagent's own A2A server. Everything below is what those implementations do today, verified on a live cluster — not an aspiration.

The key words MUST, MUST NOT, SHOULD and MAY are used as in RFC 2119. Requirements tagged **ARC-n** are checked by the conformance tool; the rest are normative but not yet machine-checked.

## 1. Transport

The harness serves the [A2A protocol](https://a2a-protocol.org) over HTTP with JSON-RPC 2.0, on one port (Agent-IDP uses `8080`), in two wire versions on the same endpoint: A2A **v1.0** (`SendMessage`, `SendStreamingMessage`; the JSON form of A2A's protobuf messages) and A2A **v0.3** (`message/send`, `message/stream`). The method name tells them apart: every v0.3 method has a `/`, no v1.0 method does. A harness MAY also serve A2A v1.0's **gRPC** binding on a port of its own, and says so on its card (ARC-13). A platform MAY run a harness that answers only one version, when told so (Agent-IDP: the class's `capabilities.a2aVersions`), by translating the other; clients see both either way. Platforms place a gateway in front of it; everything in this section holds whether a client reaches the harness directly or through the gateway.

| Endpoint | Purpose |
|---|---|
| `GET /.well-known/agent-card.json` | Agent discovery document (A2A AgentCard) |
| `POST /` | JSON-RPC 2.0 requests: `SendMessage` and `message/send` at minimum |
| `GET /healthz` | Liveness (optional; platforms MAY use the card endpoint instead) |

## 2. Discovery

- **ARC-1** — `GET /.well-known/agent-card.json` MUST return `200` with a JSON object.
- **ARC-2** — The card MUST carry `name`, `description`, `version`, and `skills` (an array, possibly empty).
- **ARC-3** — The card MUST advertise the address clients should invoke: a top-level `url` (A2A v0.3) or a `supportedInterfaces[].url` (A2A v1.0). When the platform tells the harness its public address (`AGENTIDP_A2A_URL`, §4), that value MUST be among the advertised URLs — a gateway that rewrites or proxies discovery depends on it.
- **ARC-4** — The card SHOULD carry a `protocolVersion` (top-level, or on a `supportedInterfaces` entry) and `defaultInputModes`/`defaultOutputModes`. A card SHOULD list each version it answers as a `supportedInterfaces` entry (`protocolBinding` `JSONRPC`, `protocolVersion` `1.0` and `0.3`), and a gRPC interface (`GRPC`, `1.0`) when it serves one.
- The card endpoint SHOULD answer without calling the model: platforms use it as a readiness probe, and a harness must be discoverable even while its model is unreachable.

A platform MAY answer discovery itself instead of forwarding to the harness. Agent-IDP's gateway serves each agent's card from its `AgentCard` resource (M22): the same A2A document in both the v0.3 and v1.0 shapes, plus an `agentidp.io` extension carrying ownership, policies, permissions, cost and risk. A client cannot tell the difference except by richer content, which is the point. When a platform answers discovery, ARC-1–ARC-4 test the platform's card and ARC-5–ARC-8 still test the harness.

## 3. Invocation

- **ARC-5** — `POST /` with a JSON-RPC 2.0 `message/send` request MUST return a JSON-RPC 2.0 response whose `id` echoes the request's and which carries a `result` object (not `error`) when the call succeeds.
- **ARC-6** — The `result` MUST be an A2A Message (`"kind": "message"`, `"role": "agent"`, with at least one `text` part) or an A2A Task (`"kind": "task"`) whose artifacts or history carry agent text.
- **ARC-7** — An unknown method SHOULD return JSON-RPC error `-32601`.
- **ARC-8** — A malformed request SHOULD return JSON-RPC error `-32700`.
- **ARC-9** — A harness SHOULD support `message/stream`: the same request shape, answered as `text/event-stream` with one JSON-RPC 2.0 response per event (`data: {...}`), each echoing the request `id`, whose `result` is an A2A Task, TaskStatusUpdateEvent (`kind: status-update`), TaskArtifactUpdateEvent (`kind: artifact-update`) or Message; the last event is a status update with `final: true` (or a Message). A card that advertises `capabilities.streaming: true` MUST satisfy this.
- **ARC-12** — `POST /` with an A2A v1.0 `SendMessage` request MUST return a JSON-RPC 2.0 response echoing the `id` whose `result` is `{"message": ...}` (role `ROLE_AGENT`, a part with non-empty `text`) or `{"task": ...}` whose artifacts, history or status message carry agent text.
- **ARC-12b** — `SendStreamingMessage` SHOULD be answered as `text/event-stream`, one JSON-RPC 2.0 response per event echoing the `id`, each `result` one of `{"message"}`, `{"task"}`, `{"statusUpdate"}`, `{"artifactUpdate"}`; the last is a message, or a status update or task in a state that ends the turn (`TASK_STATE_COMPLETED`, `_FAILED`, `_CANCELED`, `_REJECTED`, `_INPUT_REQUIRED`, `_AUTH_REQUIRED`: v1.0 has no `final` flag). A card that advertises `capabilities.streaming: true` MUST satisfy this.
- **ARC-13** — A harness whose card lists a `GRPC` interface SHOULD answer A2A v1.0 `SendMessage` there.
- Text input arrives as `params.message.parts[]` text parts (v0.3: `{"kind": "text", "text": ...}`; v1.0: `{"text": ...}`); a harness concatenates them as its prompt.
- A harness MUST accept a `params.message.contextId` and SHOULD return it in its result. A platform MAY supply one when the client did not (Agent-IDP's gateway does, to key sessions).
- A blocking send (no `configuration`, or v0.3 `blocking: true`) MAY be answered with a Message, as ARC-6 and ARC-12 allow. Clients MUST treat task ids as opaque: a platform MAY rewrite them on the way through (Agent-IDP scopes a session-scoped agent's task ids to their session, `agentidp:<session>:<id>`, and restores the harness's own id on the way back, so a task call reaches the sandbox that holds the task).

### 3a. Tasks

A turn MAY take a long time: a coding agent's can take an hour. So a turn is a task a client can leave and come back to.

- **ARC-14** — A send that asks not to wait (v0.3 `configuration.blocking: false`; v1.0 `configuration.returnImmediately: true`) MUST be answered at once with the A2A Task the turn runs as (v0.3 `"kind": "task"`; v1.0 `{"task": ...}`). `tasks/get` / `GetTask` MUST then answer for it with its current state, and once it ends `completed`, its answer as an artifact or in its final status message. A stream (ARC-9, ARC-12b) follows a task too.
- **ARC-14b** — A second turn in the same conversation SHOULD complete as the first did: a harness that keeps an agent process per conversation keeps it alive between turns (a later version makes this a MUST).
- **ARC-15** — `tasks/cancel` / `CancelTask` on a task that has not ended MUST end it `canceled`, and SHOULD stop the work: a harness that runs a CLI stops that process and everything it started. On a task that has ended it answers `-32002` (task not cancelable). An unknown task id is `-32001`.
- **ARC-16** — A harness MUST NOT cap a turn at a fixed length of its own, nor a model call within it (a model SDK's default timeout is such a cap). A platform MAY set `AGENTIDP_TURN_TIMEOUT_SECONDS` (§4); a turn that runs longer ends `failed`, saying so, and its subprocesses are stopped.
- **ARC-17** — `tasks/resubscribe` / `SubscribeToTask` MUST stream the task as it now stands first, then each change, and end with its final status: a client whose stream broke follows the same task again, and resubscribing to a task that already ended replays its end.
- **Steps.** While a task runs, a harness SHOULD report what it does: answer text as updates of the task's reply artifact, and each other step (thinking, a tool call and its result, a status line, a log line) as a `working` status update whose message carries the step as a data part `{"agentidp.event": {"kind", "text", "data"}}`. Every step carries metadata `"agentidp.event"` (its kind: `text`, `thinking`, `tool-use`, `tool-result`, `status`, `log`) and `"agentidp.seq"` (1, 2, ...), and a task's `history` lists its non-text steps in order, so a client that comes back late, or polls, misses nothing and can tell what it has already seen.
- **Durability.** A harness with a workspace (`AGENTIDP_WORKSPACE`) SHOULD keep its tasks there, so a finished task stays answerable after a restart or a hibernation; a task that was running when the harness stopped ends `failed`, saying why.
- **Held calls.** A platform MAY hold a model call for a person's approval (Agent-IDP's guardian, for a guardrail whose action is `approve`). The call waits until an approver decides or the approval expires; a call the harness makes again after its own timeout rejoins the same approval, so a harness SHOULD retry a call that times out while it is held rather than fail its turn. While a task's call is held the harness SHOULD say so on the task: a `status` step naming the approval when the hold starts, and the pending approvals in the task's metadata (`"agentidp.approvals"`), read from `GET /agentidp/v1/holds?session=<session>` at the model endpoint's host. While a hold is pending the task SHOULD be `input-required`, its status message naming the approval (`"agentidp.approval": {"namespace", "name", "rule", "reason", "expiresAt"}`), and `working` again once none is; a stream that follows the task ends at `input-required` (A2A), and a resubscribe follows it through the wait to its end. A harness whose A2A library ends a task's execution at `input-required` (a2a-go) keeps it `working` instead; its HarnessClass leaves `capabilities.inputRequired` off.
- **Deciding a held call.** The caller decides it on the task: a message with the task's `taskId` and a data part `{"agentidp.approval": {"namespace", "name", "verdict": "approve" | "deny", "comment"}}`. The platform records it as the caller's decision when the caller may decide approvals there (Agent-IDP: a service account of the cluster with `update` on `approvalrequests/status`, or one of an issuer the operator lists in `agentgateway.extProc.approvalTrustedIssuers`, recorded as `oidc:<subject>` and bound by that name; people decide through the platform API's `SendMessage` with the same data, `DecideApproval`, or the console) and answers the task, still `input-required` until the request is decided. The message never reaches the harness.
- **Asking the caller.** A harness whose agent asks for something mid-turn (TrueForge's tool approvals) puts the task in `input-required` with the question in its status message's metadata (`"agentidp.input"`); the caller's message on the task (`taskId`) carries the answer, and the turn goes on. A message on a task that asks for nothing is `-32602`.
- **Task brief.** A send MAY carry per-run inputs in a data part `{"agentidp.task": {...}}` (v0.3 `{"kind": "data", "data": {"agentidp.task": ...}}`; v1.0 `{"data": {"data": {"agentidp.task": ...}}}`). A harness that implements it applies the brief before the turn starts, and a harness that does not ignores the part, so a client MUST NOT depend on it for correctness. Every field is optional:
  - `env` — an object of string variables set on the processes the turn starts. A CLI kept per conversation keeps the variables of the turn that started it.
  - `files` — a list of `{"path", "content"}` written under the workspace (`AGENTIDP_WORKSPACE`). A path that is absolute or leaves the workspace is skipped, and without a workspace nothing is written.
  - `repos` — a list of `{"url"}` cloned shallow, once each, under the workspace's `repos/<name>` through the platform's egress proxy. Only `https` URLs are cloned, and without credentials: a private repository, or one the egress allowlist does not cover, is reported as a status step and does not fail the turn.
  - `tools` — a list of `{"name", "url", "headers"}` MCP servers added to the agent's tools as `task_<name>` (`http` or `https` URLs only). The egress allowlist still decides what the sandbox reaches.

  The brief is the caller's, so a harness treats its contents as untrusted input to a turn, not as configuration of the platform. It is implemented by `images/arc-shim` (`_prepare_task`), and used by the Multica connector and by [Architect](../guides/architect.md) (which sends none today: it puts the plan in the prompt).
- Push notification methods are the platform's to answer, not the harness's (a sandbox has no route out): a harness answers them `-32003` (push notifications not supported). Agent-IDP's gateway answers them for every agent it runs (`tasks/pushNotificationConfig/*`, `*TaskPushNotificationConfig*`, and `configuration.pushNotificationConfig` on a send), follows the task and POSTs each event to the callback, with its token (`A2A-Notification-Token`, and `X-A2A-Notification-Token` for v0.3) and its credentials, until the task ends. A callback is https on the public internet, or an address the operator allows (`agentgateway.extProc.pushNotifications.allowCIDRs`), and the agent's card says `capabilities.pushNotifications: true`.

Minimal exchange ([examples/](examples/)), in v1.0 and in v0.3:

```json
{"jsonrpc":"2.0","id":"1","method":"SendMessage",
 "params":{"message":{"role":"ROLE_USER","messageId":"m1","parts":[{"text":"hello"}]}}}
```
```json
{"jsonrpc":"2.0","id":"1",
 "result":{"message":{"role":"ROLE_AGENT","messageId":"a1","parts":[{"text":"hi"}]}}}
```
```json
{"jsonrpc":"2.0","id":"1","method":"message/send",
 "params":{"message":{"role":"user","messageId":"m1","parts":[{"kind":"text","text":"hello"}]}}}
```
```json
{"jsonrpc":"2.0","id":"1",
 "result":{"kind":"message","role":"agent","messageId":"a1","parts":[{"kind":"text","text":"hi"}]}}
```

## 4. Configuration: environment

The platform configures the harness only through environment variables. A harness MUST NOT require platform-specific files, sidecars, or API credentials to start.

| Variable | Meaning |
|---|---|
| `AGENTIDP_MODEL_BASE_URL` | OpenAI-compatible base URL for model calls. The platform points it at its own proxy (LiteLLM, or a guardrail sidecar in front of it); the harness MUST send every model call there and nowhere else. |
| `AGENTIDP_MODEL_NAME` | Model name to request. |
| `AGENTIDP_SYSTEM_MESSAGE` | System prompt, possibly empty. |
| `AGENTIDP_A2A_URL` | The harness's public address (ARC-3). Unset when no gateway fronts it. |
| `TOOL_<NAME>_URL` | One per tool: the tool endpoint. `<NAME>` is the tool name upper-cased with non-alphanumeric runs collapsed to `_` (`customer-search` → `TOOL_CUSTOMER_SEARCH_URL`). |
| `TOOL_<NAME>_TOKEN` | The tool's brokered credential, when it has one. Tools brokered by workload identity (SPIFFE, M21) have a URL only — the platform's gateway authenticates on the harness's behalf. |
| `TOOL_<NAME>_PROTOCOL` | How to talk to the tool: `mcp` (an MCP server) or `utcp` (`TOOL_<NAME>_URL` is a UTCP manual). Always set. |
| `TOOL_<NAME>_TOOLS` | When set, a comma-separated list: the only tools of this server or manual the harness may offer its model. |
| `AGENTIDP_WORKSPACE` | The persistent workspace directory, when the agent mounts one (`sandbox.workspace`); files there survive a suspend. Unset otherwise. |
| `AGENTIDP_TURN_TIMEOUT_SECONDS` | When set, the longest a turn may run, in seconds (ARC-16): a turn that runs longer ends `failed` and its subprocesses are stopped. Unset, a turn is bounded only by the harness's own lifetime. Agent-IDP sets it from `spec.harness.turnTimeoutSeconds`. |
| `AGENTIDP_MODEL_API_KEY` | Reserved. Agent-IDP never sets it, because the model proxy holds the credential; a harness whose client library insists on a key sends a placeholder. |

Credentials for the model are never in the environment: the model base URL is a platform-controlled proxy that holds them.

**Tools (§4b).** A harness calls a bound tool itself, over the protocol `TOOL_<NAME>_PROTOCOL` names:

- `mcp`: MCP over Streamable HTTP at `TOOL_<NAME>_URL`, whose responses may be JSON or server-sent events.
  A harness MUST speak MCP 2026-07-28, the current revision, which is stateless: no `initialize`, no
  session, and the version in every request's `_meta` and its `MCP-Protocol-Version` header. Tool
  servers the platform runs (`memory-mcp`) speak only that revision, and refuse the `initialize`
  handshake (2025-11-25 and earlier) with 400 naming it. The Go SDK (`sdk/go/arc`) and the Python
  shim (`arc_shim`) speak it; a framework's own MCP client speaks what its pinned version speaks.
- `utcp`: `TOOL_<NAME>_URL` is a UTCP manual; the harness fetches it and calls the tools it describes through
  their HTTP call templates.

When `TOOL_<NAME>_TOKEN` is set, the harness MUST present it as `Authorization: Bearer <token>`, and nothing
else; the platform presents a tool's credential the same way on the paths it calls itself (kagent's MCP client).
The token is the bare credential, never prefixed. A harness SHOULD offer its model only the tools
`TOOL_<NAME>_TOOLS` lists when that is set. Tools inside the cluster are reachable through the harness's network
policy; tools outside it are reached through the platform's egress proxy (`HTTPS_PROXY`), which may refuse them.

**The author's own configuration.** `spec.harness.command` and `args` replace the image's entrypoint and
arguments, and `spec.harness.env` adds variables, as literals or from a Secret or ConfigMap key. Every name
above belongs to the platform: admission refuses any `AGENTIDP_*` or `TOOL_*` name, and `HTTP_PROXY`,
`HTTPS_PROXY` and `NO_PROXY` in either case (the platform sets those when a guardian egress proxy is in front
of the harness). None of the three applies to a Declarative harness, which runs kagent's own image, or to a
shared warm pool, whose template is fixed.

**Harness classes.** Any `spec.harness.type` other than `Declarative` and `Custom` names a cluster-scoped
`HarnessClass`, matched case-insensitively (`LangGraph` runs the class `langgraph`). The class supplies the image
(tag or digest), what the harness does with what it is given (`capabilities`: whether it calls bound tools, which
tool protocols it reads, whether it works in a workspace, and which A2A versions it answers — both unless it says
otherwise, in which case the gateway's session router translates the other), and container defaults (`command`, `args`, `env`) that
an agent's own values override. The chart ships one class per catalog harness (the list, generated from
`hack/harness-catalog.yaml`, is [harness-catalog.md](../guides/harness-catalog.md)), and an
installation adds its own with `kubectl apply`; an agent whose class does not exist reports
`HarnessClassNotFound` until it does. Every built-in image is written to this contract on the shared `images/arc-shim` server: the framework adapter implements one
`reply` and the shim does discovery, both JSON-RPC versions, the error codes, `contextId`
continuity, the §5 header and the tool clients. A Go harness gets the same from the SDK in `sdk/go/arc`,
which adds the gRPC binding. A model base URL is all a framework gets, so a CLI-shaped harness (Claude Code,
Goose, Aider, SWE-agent, OpenHands) points its own provider setting at it: Claude Code speaks the Anthropic
Messages API, which the platform's LiteLLM serves at `/v1/messages` behind the same guardian (sent as
`Authorization: Bearer` via `ANTHROPIC_AUTH_TOKEN`, the header the guardian replaces; LiteLLM v1.97 bridges
it to the backend's OpenAI **Responses** API, so an OpenAI-compatible backend behind LiteLLM must serve
`/v1/responses` — OpenAI and vLLM do, and so does `images/mockllm`).

> **kagent 1.0 note.** kagent's own `byo` Harness is a different contract: A2A **gRPC** on port 80,
> readiness HTTP `/readyz` on 8081, every task recorded in the kagent controller's task store, its
> configuration from kagent's runtime bootstrap bundle, a digest-pinned image, and no credentials in env. An image
> written to this contract meets it through **arc-kagent-bridge** (`sdk/go/arc/cmd/arc-kagent-bridge`),
> which every built-in harness image and harness-echo carry at `/usr/local/bin/arc-kagent-bridge`. On
> kagent 1.0 an agent with an explicit `sandbox.enabled: false` whose image carries it — a Custom image,
> or a HarnessClass with `capabilities.kagentBYO` — runs as a byo Harness: kagent runs the bridge, which
> serves kagent's side with kagent's own runtime library and runs the harness's command as its child on
> `127.0.0.1:8080` with this contract's environment built from kagent's config: `AGENTIDP_MODEL_*`
> pointing at a model proxy on localhost, which adds the session's own LiteLLM key to each call
> (kagent passes the caller's bearer through, and the proxy finds the session by the §5 header), the
> template's system message, `AGENTIDP_WORKSPACE=/data` (kagent's durable directory), and a
> `TOOL_<NAME>_*` set per RemoteMCPServer kagent resolved, `<NAME>` from the server's host. Admission
> holds such an agent to a digest-pinned image, the harness's command, literal env values, RemoteMCPServer
> tools only (kagent hands a runtime no other kind), and room in the actor's 32 variables. With
> `sandbox.enabled` unset a Custom or class harness runs in agent-sandbox, as everywhere else.
> Declarative agents conform through the platform's session-router bridge, which is what the gateway
> exposes, in both JSON-RPC versions.

## 5. Sessions and attribution

- A platform MAY set the `x-agentidp-session` header on inbound `POST /` requests, identifying the session the call belongs to.
- A platform MAY also set `x-agentidp-agent` (`<namespace>/<agent name>`) alongside it. A harness MAY ignore both; it MUST NOT reject a request for carrying them.
- A harness serving an agent whose sandbox is scoped per session MUST keep the inbound `params.message.contextId`: minting its own re-keys the conversation to a different session, and therefore to a different sandbox.
- A harness MUST forward that header, unchanged, on the model calls made while handling the request. Without it the platform cannot attribute model spend to the session — only to the agent.
- Callers authenticate to the platform, not to the harness. A platform SHOULD remove the caller's credential before the request reaches the harness (Agent-IDP's gateway validates the caller's JWT and removes it), so a harness never holds, logs or forwards it; a harness MUST NOT require an `Authorization` header on inbound requests unless it is run without a platform in front of it (the Go SDK's `ARC_INBOUND_TOKEN`).
- A platform MUST NOT pass a caller's `x-agentidp-*` headers to a harness: those are the platform's to set. Agent-IDP's gateway removes every such header a caller sends.
- An agent the platform fronts but does not run (Agent-IDP's `harness.type: External`, [docs/guides/external-agents.md](../guides/external-agents.md)) is outside this contract, except for its A2A JSON-RPC interface and card. It receives no `x-agentidp-*` header and no `AGENTIDP_*` environment. It may require its own credential, which the platform presents for it.

## 6. Security posture expected of a harness

- Model and tool calls go only to the addresses in §4; platforms MAY enforce this with network policy and egress control, and a conforming harness MUST work under it.
- **ARC-18** — A harness MUST complete a turn whose model call the platform holds for approval. A held call that asked for a stream is answered, within twenty seconds, with its 200 and event-stream headers, then an SSE comment (`: ...`) every 15 seconds until a person decides, then the model's events, or an SSE error event if the call was denied: the harness's client reads past the comments and keeps the connection while they come. A call that did not ask for a stream is answered when the hold ends, so its client must wait as long as the turn may (ARC-16).
- **ARC-19** — A harness MUST work with every Linux capability dropped and privilege escalation off, as a non-root user, with no Kubernetes service-account token, and under a sandboxing runtime (Agent-IDP: gVisor). It MUST NOT need to install anything, update itself or reach a telemetry endpoint at run time: the image carries what it runs, and its non-model traffic stays off.
- **ARC-20** — A harness MUST work when its sandbox reaches only the platform: the cluster's DNS and the addresses in §4. Agent-IDP's sandboxes do not reach the Kubernetes API, the internet or another tenant's pods.
- **ARC-22** — A harness SHOULD complete a turn whose model's tool call the platform's policy refuses: the call is withheld before the harness sees it, and the model's answer is replaced with the refusal as text (Agent-IDP: an `intutic-proxy` guardrail policy, `docs/guides/intutic.md`). The refused tool does not run, and the harness's other tools still do.
- **ARC-23** — A harness SHOULD ask the platform's tool-call gate before each call to a tool the platform binds (§4b), when the platform names one (`AGENTIDP_INTUTIC_GATE_URL`): it POSTs `{"tool", "input", "session"}`, the tool's name as its binding offers it (prefixed with the binding where two bindings offer the same name), its arguments and the turn's session, and runs the call only on `{"allowed": true}`. Otherwise the call answers as a tool's own error does (`error: ` and the gate's `message`), so the model reads why and the turn goes on, and a gate that cannot be reached refuses (Agent-IDP: an `intutic-proxy` policy's `intutic.toolGates`, Intutic's own gates; a held call runs once a person approves it). Agent-IDP's harness shim and SDKs do; a harness class says so with `capabilities.toolGates`.
- **ARC-24** — A coding harness whose own tools (its shell, file edits) run inside the sandbox SHOULD load the hook files the platform's gates install for it (`AGENTIDP_INTUTIC_HOOKS_HOME`: a directory of files to merge into its own home, ready once a `ready` file exists beside it), so its own calls are asked of the same gate. A call the hook refuses or holds is not run, and the turn goes on (Agent-IDP: Intutic's per-CLI hooks, `intutic gates install --harness <name>`; a harness class names its hook with `capabilities.intuticHooks`).

## 7. Conformance

A harness conforms when every MUST requirement passes against it — directly, or through the platform's gateway. Run:

```sh
kubectl -n <namespace> create token <serviceaccount> --audience agentidp-gateway > /tmp/token
go run ./cmd/agent-conformance --url http://<gateway>/a2a/<namespace>/<agent>/ --token-file /tmp/token
```

(`--token-file` carries the caller's token Agent-IDP's gateway requires; a harness reached directly needs none.)

The posture of a running sandbox is checked in its cluster, with the kubeconfig's rights to read pods and RuntimeClasses and to run a pod in the sandbox's namespace:

```sh
go run ./cmd/agent-conformance --posture <namespace>/<sandbox-pod> --refuse <another-tenant-pod-ip>:<port>
```

- **ARC-19** (MUST, §6), read from the pod: a RuntimeClass whose handler is gVisor (`runsc`) or Kata; no service-account token; every container non-root, with every capability dropped and privilege escalation off; no Secret and no literal credential in the harness's environment (the guardian's key is the platform's).
- **ARC-20** (MUST, §6): a probe pod, selected by exactly the NetworkPolicies that select the sandbox and under its RuntimeClass, resolves a name through the cluster's DNS and does not connect to the Kubernetes API, an address on the internet, or each `--refuse` address.

Agent-IDP's e2e suite runs it on both reference harnesses (`M45:`) and on every catalog harness in the nightly lane (`M45b:`), with a listener in a namespace that has no policy of its own as the other tenant.

Agent-IDP's e2e suite runs the checker through the live gateway against a kagent-routed agent, both reference harnesses (`harness-echo`, `harness-chat`; sandboxed) and the catalog's light tier (`M25:`), and against its nightly tier, the coding agents and agent servers, in the nightly lane (`M25b:`; the tiers are `hack/harness-catalog.yaml`'s). Before an image joins either matrix it passes the same checker locally (`make harness-conformance IMAGE=<ref>`; CI `harness-conformance.yml`), where the test doubles make three more requirements checkable (mock-mcp, like `memory-mcp`, speaks only MCP 2026-07-28):

- **ARC-10** (MUST for a harness that calls its tools): bound to mock-mcp's echo tool, and in a second run to mock-utcp's, the harness calls the tool when its model (mockllm) asks and answers with the result.
- **ARC-10b** (SHOULD): the model is offered only the tools `TOOL_<NAME>_TOOLS` allows; mock-mcp also serves a `reverse` tool the binding leaves out.
- **ARC-11** (MUST, §5): the harness's model calls carry the `x-agentidp-session` header it was called with, read back from mockllm's request log.
- **ARC-15** (MUST, §3a): mockllm holds a turn (`mockllm-slow-60` in the prompt) long enough for the checker to cancel its task mid-turn.
- **ARC-18** (MUST, §6): mockllm holds a streamed model call (`mockllm-held-45`) with an SSE comment every ten seconds, as the guardian keeps a held call alive, before it answers; the turn completes (`ARC_HELD` sets the length).
- **ARC-19** (MUST, §6): the local run starts the harness with every capability dropped and `no-new-privileges`, as a non-root user; in a cluster, `--posture` checks the rest (above).
- **ARC-21** (SHOULD, §3a): the local run mounts a workspace volume, restarts the harness after ARC-14, and asks for that task again: it is still there, completed.
- **ARC-21b** (SHOULD, §3a): after that restart, a new turn in the same conversation completes with the agent's text. An agent that resumes a session it saved must find what it saved, its model URL included, still good (`arc-shim`'s session model URL is the same in every process for that reason).
- **ARC-22** (SHOULD, §6): with `ARC_INTUTIC=1`, a third run puts the harness's model behind the guardian and Intutic's proxy (`images/intutic-proxy`), wired as a sandbox wires them, with mock-mcp's echo and reverse tools bound. A turn whose prompt carries `mockllm-call-reverse` runs the reverse tool; with an SOP denying that tool, under the name the harness offered it to the model (read from mockllm's log), the same turn completes without running it, and the echo tool still answers. A harness that offers its tools through a catalog (a search tool and a call tool: Grok Build's `use_tool`, eve's `eve__tool`, Antigravity's `call_mcp_tool`) calls the reverse tool through the call tool, so the SOP refuses that call tool's calls whose arguments name it (a `hook_rule`). (A Gemini-API harness's calls the guardian translates to Chat Completions for the proxy.) A harness on a vendor's hosted model skips it.
- **ARC-23** (SHOULD, §6): in the same run, for a class with `capabilities.toolGates`, Intutic's tool-call gates (`images/intutic-gates`) run beside the harness, which is given their URL. With an SOP holding the reverse tool (`review_before`), the probe turn completes without running it, and the echo tool still answers. One on a vendor's hosted model skips it.
- **ARC-24** (SHOULD, §6): in the same run, for a class with `capabilities.intuticHooks`, the gates install that CLI's hooks and the harness merges them. A turn whose prompt carries `mockllm-call-shell` makes mockllm call the harness's own shell tool (the first tool it offers named like one, with a command that writes a marker); with an SOP holding that tool under its offered name, the turn completes and the command does not run.
- **ARC-16** (MUST, §3a): with `ARC_LONG=11m`, mockllm holds a turn past the ten-minute cap CLI harnesses used to have (and model SDKs still default to), and it completes. The hold is per turn: every model call of the turn, a retried one included, is answered at the same deadline. It takes that long, so it runs on request (`ARC_LONG=11m make harness-conformance IMAGE=<ref>`); Agent-IDP's nightly lane runs a twenty-minute turn through the gateway (`M38b`).

The local run also publishes a gRPC port (`ARC_GRPC_PORT`, the Go SDK's switch), so ARC-13 is checked for a harness that serves one. Every built-in image passes every check; there are no exemptions. A harness whose class declares one A2A version is checked in that version (`-a2a-versions`, `ARC_A2A_VERSIONS=0.3`): its v0.3 checks (ARC-5, 6, 9) or its v1.0 checks (ARC-12, 12b), with the tool and session checks sent in the version it answers.

## Changes

- **0.6.1** (2026-11-02): the `agentidp.task` data part, which `images/arc-shim` has applied since the Multica connector, written down (§3a, *Task brief*): `env`, `files`, `repos`, `tools`. Not machine-checked: a harness that ignores it still conforms.
- **0.6.0** (2026-10-27): a coding harness's own tools asked of the platform's gate through the hooks it installs (ARC-24, §6, SHOULD); `-refused-shell` on the checker. ARC-22 refuses a catalog harness's call tool by its arguments (`$ARC_REFUSED_ARG`).
- **0.5.0** (2026-10-27): the platform's tool-call gate, asked before each bound tool call (ARC-23, §6, SHOULD), checked with Intutic's gates; `-refused-at-gate` on the checker. ARC-14b's note no longer names a version for its MUST.
- **0.4.0** (2026-10-27): a model's tool call the platform's policy refuses (ARC-22, §6, SHOULD), checked behind Intutic's proxy; `-refuse-cmd` on the checker.
- **0.3.2** (2026-10-25): two SHOULDs the catalog's new harnesses showed were missing: a second turn in a conversation completes (ARC-14b), and so does a turn after a restart (ARC-21b).
- **0.3.1** (2026-10-25): a task whose model call is held is `input-required`, and its caller decides the approval on the task (§3a); a harness can ask its caller mid-turn (§3a); a model call held for approval is kept alive, and a harness completes the turn (ARC-18, §6); what a sandbox reaches (ARC-20, §6), and both posture rules checked on a running sandbox (`agent-conformance --posture`). Agent-IDP's sandboxes now require a non-root user (`runAsNonRoot`): an image's `USER` must be numeric.

- **0.3.0** (2026-10-24): the security posture a harness must run under (ARC-19, §6) and durable tasks (ARC-21). Turns are tasks (§3a). A send that asks not to wait answers a task (ARC-14), which can be cancelled (ARC-15) and resubscribed to (ARC-17); no harness caps a turn of its own, and `AGENTIDP_TURN_TIMEOUT_SECONDS` is the platform's bound (ARC-16); a running task reports its steps, numbered, and the model calls held for approval; tasks survive a restart where there is a workspace. Task calls are no longer optional.

- **0.2.2** (2026-10-23): bound MCP tools are MCP 2026-07-28 only (§4b): the handshake fallback is gone, a harness MUST speak the stateless revision, and ARC-10c is folded into ARC-10, whose mock-mcp now speaks only that revision.
- **0.2.1** (2026-10-20): MCP 2026-07-28 for bound tools (§4b): a harness SHOULD speak the stateless revision and fall back to the handshake; ARC-10c checks it.
- **0.2** (2026-09-28): A2A v1.0 JSON-RPC (`SendMessage`, `SendStreamingMessage`) on the same endpoint as v0.3 (ARC-12, ARC-12b); the optional A2A v1.0 gRPC binding (ARC-13); the card lists each version it answers; a harness that answers one version is run with the other translated; task calls and opaque, platform-scoped task ids (§3); bound tools (§4b) and the checks that go with them (ARC-10, ARC-10b, ARC-11); the author's own `command`, `args` and `env`; harness classes.
- **0.1** (2026-09-18): the first draft: discovery, `message/send` and `message/stream` (A2A v0.3), the environment, session attribution.

## Annex A (legacy): `/v1/tasks`

Before M15, Agent-IDP documented a separate `POST /v1/tasks` contract for sandboxed harnesses. It was never a different protocol — the reference harness answered it with the same A2A handler — and it is superseded by §3. Platforms SHOULD NOT depend on it; harnesses MAY keep accepting A2A requests on that path for one more release.

## Annex B: relation to other specifications

- **A2A** defines the wire protocol (§1–3). This contract narrows it to what a platform needs from a harness and adds configuration (§4) and attribution (§5), which A2A leaves to deployments.
- **MCP** is how harnesses reach tools. The platform brokers tool access (URLs, credentials or workload identity) and hands it over through §4; the contract does not constrain the MCP traffic itself.
- **Kubernetes** is the reference platform, but nothing here requires it: every requirement is expressed in HTTP and environment variables.
