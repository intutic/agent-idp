# kagent v1.0 (v1alpha3): what moves where, and what it means for us

A mapping spike, 2026-09-22, against `kagent-dev/kagent` **v1.0.0-alpha1** (published
2026-09-18). Read from the CRD schemas and the release notes, not from docs — there are none
yet for v1. Everything here is what an alpha says; treat field names as likely to move.

## The shape change, in one paragraph

kagent 0.x had an `Agent`: one object, one Deployment, one runtime per agent. v1 splits that
into **`AgentTemplate`** ("portable agent behavior": prompt, model, tools, skills, plugins) and
**`Harness`** ("a reusable runtime and its infrastructure policy": `kagent` | `claude` | `codex`
| `byo`, plus `workload` image and a `substrate` policy with `workerPoolRef` and
`snapshotPolicy`). A Harness declares which templates it may serve (`allowedAgentTemplates`).
The release notes fill in the rest: "agent instance lifecycle contracts", "immutable
revisions" for templates, "BYO A2A harness", "Initial Claude Code Support", "Initial Codex
Support", substrate "resume from golden snapshot", and `isolateSessions`.

So kagent is becoming a **shared-runtime** system: one Harness process serves many templates
out of a warm worker pool. Agent-IDP is a **one-runtime-per-agent** system: one Deployment (or
one Sandbox) per `ManagedAgent`, because that is where our isolation, network policy, SPIFFE
identity and metering attach. That difference, not any field name, is the migration.

## Correction from reading the alpha2 source (2026-09-23): there is no runtime pod at all

The paragraph above was written from the CRDs. The controller tells a stronger story:

- **No per-agent Deployment or Service exists.** Each admitted `(AgentTemplate, Harness)` pair is
  compiled into an immutable revision, registered as an **Agent Substrate** `ActorTemplate`, and
  agents run as Substrate **actors** in a gVisor `WorkerPool`. Substrate (`ate-system`: ate-api,
  the atenet router, CA/JWT pools, PostgreSQL) is a hard dependency of the kagent controller.
- **Invocation changed protocol.** A client first calls gRPC `AgentInstanceService.CreateAgentInstance`
  for the pair, then speaks **A2A v1.0 over gRPC** to the kagent controller (`:8083`) with metadata
  `x-kagent-agent-instance-id`. `AgentInstance` is not a CRD; it is a row in kagent's database, and
  it **carries the A2A `context_id`** — an instance is a conversation, not an agent. Instances are
  scoped to the principal (`x-user-id`) that created them.
- **The BYO harness contract, as compiled** (still called "private" by the CRD): a `@sha256`-pinned
  image with an explicit `workload.command`, A2A **gRPC on port 80**, readiness HTTP `/readyz` on
  **8081**, env = `Harness.spec.env` + `KAGENT_CONFIG_JSON` (the ADK config for the pair — so
  per-template after all) + `KAGENT_AGENT_CARD_JSON` + six trust-bundle variables, ≤32 env vars,
  and **credentials never in env**: Substrate's egress gateway injects them by hostname.
- `Harness.status` is never written by the alpha2 controller; readiness lives in
  `AgentTemplate.status.harnesses[]` (`Accepted` → `ResolvedRefs` → `Compatible` → `Ready`).
- WorkerPool and Secrets resolve in the AgentTemplate's **own namespace**: each namespace that hosts
  agents needs its own Substrate `WorkerPool` (confirmed live 2026-09-23 — `WorkerPool
  "e2e-m4b/kagent-default" not found` while kagent's pool sat in `kagent/`) and a Substrate credential
  policy (`credentialProvider.namespacePolicies`). Both are tenant-onboarding steps this platform does
  not automate; the M4b gate creates the pool by hand.

## Since 1.0.0-alpha16 (adopted 2026-10-20): Agent, Session, `api.kagent.dev`

The sections below describe alpha1–alpha4 and are kept as the record of what was learnt. From
alpha5 to alpha16 the 1.0 API changed shape again, and the adapter follows it:

- **Group rename.** Every 1.0 kind moved from `kagent.dev/v1alpha3` to `api.kagent.dev/v1alpha3`
  (`pkg/kagent.GroupV1`); kagent 0.10.x kept `kagent.dev/v1alpha2`.
- **An `Agent` kind binds the pair.** `Agent.spec{harnessRef, template.{ref|inline},
  egressPolicyRefs}`. The operator renders Harness, AgentTemplate, then Agent per ManagedAgent;
  `allowedAgentTemplates` is gone from the Harness. Readiness is `Agent.status.conditions[Ready]`
  plus `latestSuccessfulRevision` (`pkg/kagent.AgentReadyV1`, reason `AgentReady`); the
  AgentTemplate has no status.
- **Sessions replace AgentInstances.** gRPC `kagent.api.v1.SessionService`
  (`CreateSession{agent, request_id}`, `GetSession`, `DeleteSession`; vendored in
  `third_party/proto/kagent/api/v1`, generated into `pkg/kagent/sessionpb`). A Session is pinned to
  the Agent's prepared revision, and its id *is* the A2A `contextId`. The session router sends
  A2A gRPC with `tenant="<ns>/<agent>"` and `contextId=<session id>`; the old
  `x-kagent-agent-instance-id` header is gone. `AgentSession.status.kagentInstanceID` now holds the
  Session id.
- **`tokenPassthrough`** replaces `apiKeyPassthrough` on the ModelConfig; per-session metering is
  unchanged.
- **Egress.** kagent infers the EgressPolicy origins for the model and each RemoteMCPServer, so
  the operator renders none. Substrate's egress gateway needs full DNS names: a RemoteMCPServer
  host with no dot or ending in `.svc` is reported on the harness condition (`shortToolHosts`).
- **byo runtime config.** The config is protojson of `kagent.config.v1.ADKConfig` (snake_case
  names); arc-kagent-bridge parses it with kagent's generated Go package. Until alpha17 it arrived
  in `KAGENT_CONFIG_JSON`; from 1.0.0 the actor gets only `KAGENT_BOOTSTRAP_JSON`, a descriptor
  (control-plane URL, revision, sha256) for a bundle the runtime fetches over gRPC and verifies,
  and the bridge loads it with kagent's own `config.MaterializeFromBootstrap`. Credentials
  arrive as the placeholder `kagent-credential-injected`, which the egress gateway replaces.
- **Install** is kagent's own CLI (`kagent install`), with Substrate 1.0.0 (0.6.0-alpha3 until 2026-11-11): WorkerPool
  `spec.sandboxClasses[{name, configRef}]` replaces `sandboxClass`, and the worker image is
  `ateworker-gvisor`. See the lane doc. kagent 1.0.1 still installs Substrate 1.0.0, from its fork
  `kagent-dev/substrate`, whose egress gateway is agentgateway: upstream agent-substrate 1.0.1's fix
  (its Envoy egress resolving a `*` rule to a cloud metadata address) does not apply to it, and
  sandbox conformance's `metadata` check holds on it (2026-12-01).

## What we built on it (item 3, 2026-09-23)

The adapter is **version-aware; since 2026-09-24 the default is v1alpha3** (kagent 1.0 on Agent
Substrate). The kagent 0.10.x (`v1alpha2`) rendering was removed on 2026-10-23, ahead of kagent 1.0 GA, by
the user's decision; `KAGENT_API_VERSION=v1alpha2` now stops the operator at startup.

| ManagedAgent | kagent v1alpha3 objects and behaviour |
|---|---|
| Declarative harness | one `AgentTemplate` (`systemPrompt`, `modelConfig`, `tools[].mcp` for RemoteMCPServer tools) labelled `platform.agentidp.io/agent=<name>`, plus one `Harness` (`kagent: {}`, kagent's digest-pinned ADK image from `KAGENT_ADK_IMAGE`, `substrate.workerPoolRef`/`snapshotPolicy.location` from `KAGENT_WORKER_POOL`/`KAGENT_SNAPSHOT_LOCATION`) selecting exactly that label. `HarnessReady` follows the template's status entry for that harness. `spec.replicas` is ignored and said so; kmcp `MCPServer` tools are dropped and named. |
| Custom harness | always sandboxed on kagent 1.0: the webhook defaults `sandbox.enabled: true` (kagent's byo Harness — gRPC A2A on :80, `/readyz` on :8081, no env credentials — cannot run an Agent Runtime Contract image). An object admitted without the webhook reports `HarnessReady=False/SandboxRequiredOnKagentV1`. |
| Custom harness, sandboxed | unchanged — agent-sandbox owns it, kagent has no role. |
| Catalog harness (any `type` in [harness-catalog.md](../guides/harness-catalog.md): `LangGraph`, `ClaudeCode`, …) | resolved to its `HarnessClass`'s image (`HarnessClassNotFound` when the class does not exist) and always sandboxed on kagent 1.0, exactly like Custom; kagent never sees a catalog agent. |
| Every session (alpha4; since alpha16 a kagent **Session**, see above) | the operator creates **one `AgentInstance` per `AgentSession`** (`pkg/kagent/instance`; request_id = session UID), records `status.kagentInstanceID`, deletes it when the session ends or is deleted (a finalizer — the instance is not a Kubernetes object). |
| Every request | the gateway's **session router** (built for `sandbox.scope: session`) is the agent's backend; it bridges the v0.3 `message/send` JSON-RPC to A2A v1.0 `SendMessage` over gRPC against the session's instance and translates the reply, keeping the client's `contextId`. `message/send` is aggregated into one response; `message/stream` is relayed as server-sent events (ARC-9). |
| Model, tools | `ModelConfig` and `RemoteMCPServer` render at v1alpha3 with identical spec fields. |

**Recorded gaps on this path.** M9 metering attribution is closed (Part 1 S4, 2026-09-24): the
session router sends each session's own LiteLLM virtual key as the A2A bearer, the ModelConfig is
rendered with `apiKeyPassthrough` so kagent's ADK forwards it to the model, and LiteLLM's spans
carry the session in the key alias (`ma-<ns>-<agent>+<session>`); the guardian in front of a
kagent-routed agent passes that bearer through instead of swapping in the agent's key. The
consequence is deliberate: on kagent 1.0 an agent is callable only through the gateway, since
nothing else sends a model credential. Network isolation on this path is **per pool and namespace**, not per agent:
workers are shared by every actor on a WorkerPool, so the Workspace reconciler owns one NetworkPolicy
over the pool's `ate.dev/worker-pool` pods (`pkg/netpolicy`: ingress from `ate-system` and `kagent`,
egress to DNS, `ate-system` and `kagent` — an actor reaches a model or a tool only through Substrate's
egress gateway) and `NetworkReady` says so (`WorkerPoolNetworkPolicy`). No SPIFFE SVID attaches to an
actor: Substrate runs its own PKI (pod certificates, CA and JWT pools), not SPIRE, and identity toward
tools already flows through the gateway's SVID (M21). Sandboxed harnesses admit ingress only from the
gateway proxy and ext-proc pods (by pod label, in the release namespace) plus their own namespace.
Streaming (`message/stream`) is bridged since 2026-09-24 (SSE, one JSON-RPC response per A2A event; ARC-9). Whether Substrate's credential injection works over
plain `http://` (LiteLLM, mockllm) is what the live lane records.

## Field mapping: what `pkg/kagent` renders today → v1alpha3

### `Agent` (Declarative) → `AgentTemplate` + `Harness{kagent}`

| We render (`v1alpha2 Agent.spec`) | v1alpha3 home | Notes |
|---|---|---|
| `type: Declarative` | `Harness.spec.kagent: {}` | The runtime choice moves to the Harness |
| `declarative.modelConfig` | `AgentTemplate.spec.modelConfig.name` | Direct |
| `declarative.systemMessage` | `AgentTemplate.spec.systemPrompt` (or `systemPromptFrom` ConfigMap) | Direct |
| `declarative.tools[]` (MCP server refs) | `AgentTemplate.spec.tools[].mcp{server, tools, requireApproval}` | Direct, plus a `requireApproval` flag that did not exist — see overlaps |
| `declarative.deployment.replicas` | **nowhere** | Capacity moves to `Harness.spec.substrate.workerPoolRef` — a pool shared across templates |
| `declarative.stream: false` | **not visible** in either CRD | Presumably a runtime default now; confirm at GA |
| `declarative.executeCodeBlocks: false` | **not visible** | Same |

### `Agent` (BYO) → `Harness{byo}`

| We render | v1alpha3 home | Notes |
|---|---|---|
| `type: BYO` | `Harness.spec.byo: {}` | Its CRD description: *"selects an image that implements **kagent's private A2A contract**"* |
| `byo.deployment.image` | `Harness.spec.workload.image` (+ `command`, `args`) | Direct |
| `byo.deployment.env` — our `AGENTIDP_*` variables | `Harness.spec.env[]` with `value` or `credentialRef{name,key}` | **Mismatch of scope.** Our env is *per agent* (model URL, system message, public URL, tool URLs and credentials). `Harness.env` is *per runtime*, shared by every template the Harness serves. There is no per-template env on `AgentTemplate`. |
| `byo.deployment.replicas` | **nowhere** | Worker pool again |

### `ModelConfig` → `ModelConfig` (v1alpha3)

| We render | v1alpha3 | Notes |
|---|---|---|
| `provider`, `model`, `baseUrl` | `provider` (enum: OpenAI, Anthropic, AzureOpenAI, Ollama, Gemini, …), `model`, `openAI.baseUrl` | Direct. Our LiteLLM-fronted routing is `provider: OpenAI` + `openAI.baseUrl`, exactly as today. A self-hosted agent (`backend: VLLM/SGLang/Ollama`, `modelPoolRef`) is rendered the same way: `model` is its pool's router name (`ModelPool.status.liteLLMModelName`, `pool-<ns>-<name>`), which LiteLLM routes to the pool's `servingEndpoint` — kagent's own `Ollama` provider is not used, because the pool, not the actor, owns the model |
| API key secret | `apiKeySecret`, `apiKeySecretKey` | Direct; `apiKeyPassthrough` is new |

### `RemoteMCPServer` → `RemoteMCPServer` (v1alpha3)

| We render | v1alpha3 | Notes |
|---|---|---|
| `url`, `description`, `headersFrom[]{name, value, valueFrom}` | Same fields | Direct. `allowedNamespaces`, `tls`, `protocol` are new; the SPIFFE `url` patch (M21) still lands on `spec.url` |

**Summary:** ModelConfig and RemoteMCPServer are renames. The Agent split is the work, and the
two things with **no home** — per-agent BYO configuration, and a replica count — are the
substantive upstream asks.

## Where kagent v1 now overlaps what we built

| kagent v1 | Ours | Read |
|---|---|---|
| `Harness.claude`, `Harness.codex` — real Claude Code and Codex runtimes | `images/harness-claudecode` — Anthropic's Claude Code CLI on `images/arc-shim`, the `ClaudeCode` catalog entry, with Aider, OpenHands, SWE-agent and Goose beside it | **Two contracts, both real.** Theirs is a gRPC byo Harness on Substrate; ours runs the same CLI in agent-sandbox behind the guardian, with the model reached through LiteLLM's `/v1/messages`. Adopt theirs for Substrate-run coding agents at GA; the catalog stays for the sandboxed path |
| `substrate.workerPoolRef`, `snapshotPolicy`, "resume from golden snapshot" | agent-sandbox `SandboxWarmPool` + `SandboxClaim` (M5) | Two warm-pool systems. Ours is a Kubernetes SIG project with a RuntimeClass story (gVisor/Kata); theirs is kagent-internal. **Keep ours for sandboxed agents; do not run both for one agent.** Since 2026-11-11 a `SandboxClass` names which of the two an agent or a SandboxService uses ([provider-hub.md](provider-hub.md)); one agent still runs in one |
| `isolateSessions` (#2153, #2504 — merged Jul/Aug 2026) | Nothing of ours, on a second read | **Not the same thing as item 2** (per-session sandbox claims), which this row first claimed. It is a per-tool flag on `tools[].type: Agent` that mints a fresh A2A `context_id` for each call a coordinator makes to a sub-agent, so parallel fan-out does not share one session. That is caller-side conversation isolation; a per-session SandboxClaim is runtime isolation of the callee. The one thing we might borrow is the *vocabulary*: if our AgentSession ever grows a per-call mode for agent-to-agent tools, their flag name is the precedent |
| `tools[].mcp.requireApproval` | `ApprovalPolicy` / `ApprovalRequest` (M18), RBAC-enforced | Complementary, not duplicate. Theirs is a per-tool flag inside the agent; ours is a platform policy with an audit trail. The interesting question is whether their flag can *call* our approval flow |
| "agent instance lifecycle contracts" (#2427) | The Agent Runtime Contract (M25) | Different layer — theirs is kagent-internal lifecycle, ours is the wire contract — but the vocabulary is converging, and that is the moment to align it |

## The decision: (a) render theirs from ours, or (b) reference theirs from ours

**(a) — keep `ManagedAgent.spec.harness` as the contract; render `Harness` + `AgentTemplate`
from it when the runtime is kagent.** The Agent Runtime Contract stays platform-neutral and
stays ours; sandboxed and BYO-without-kagent agents keep working unchanged; the kagent
adapter becomes two builders instead of one. Cost: we render **one Harness per ManagedAgent**,
forfeiting kagent's template-sharing efficiency — deliberately, because one runtime per agent
is where our isolation and metering attach.

**(b) — let a `ManagedAgent` reference an existing kagent `Harness` by name.** Less code,
and it uses their warm pools and their Claude/Codex runtimes directly. Cost: kagent's API
becomes ours by proxy — a `ManagedAgent` would only be as portable as the Harness it names,
and the contract we spent M25 specifying stops being the thing that defines an agent here.

**Recommendation: (a), with one door left open.** Render one Harness per agent by default.
Add, at GA and only if their Claude/Codex runtimes are worth it, an explicit
`spec.harness.type: KagentHarness` with a `harnessRef` — the opt-in version of (b), for the
agents that want their runtimes, without making it the model for everything.

## Upstream asks, in priority order

These are the rows above marked *nowhere* or *mismatch*, and they are the substantive content
for [kagent#2884](https://github.com/kagent-dev/kagent/issues/2884):

1. **Document the BYO contract.** Their own CRD calls it private. We reverse-engineered it from
   0.9.x; the eight requirements in #2884 are the draft. The `byo` harness is now the natural
   home for that documentation.
2. **Per-template configuration for BYO harnesses.** `Harness.env` is shared across every
   template a harness serves; a BYO image that needs to know *which* agent it is (public URL,
   system message, tool credentials) has nowhere per-template to learn it. Either
   `AgentTemplate.spec.env`, or a documented convention for how a BYO runtime discovers its
   template at request time.
3. **Forward a session identifier to the model.** Unchanged from #2884 item 3; nothing in
   v1alpha3 addresses it.
4. **How does `replicas` translate?** If capacity is now only a worker-pool property, say so —
   platforms that size per agent need to know it is gone.

## What to do, and when

- **Now:** post the mapping's asks on #2884 (done alongside this document). Do not build against
  v1alpha3.
- **At each alpha/RC:** re-run the two schema dumps that produced the tables above (they are
  four `curl` + `yaml` calls) and update the *nowhere* rows. The asks change if they land.
- **Default since 2026-09-24 (by the user's decision):** (a) is implemented and is the default
  path — `BuildAgentTemplate`/`BuildKagentHarness`; the v1alpha2 builders were removed on 2026-10-23.
  `hack/vendor-kagent-crds.sh` re-vendors the v1 CRDs; the dev kind cluster, the fleet's Substrate
  spoke and the GKE lanes all run Substrate; the M4b gate is part of `make e2e-fast`.
- **Item 2 of the trigger-gated plan (per-session claims):** does *not* wait on kagent — see the
  corrected overlap row; `isolateSessions` is a different layer.
- **v1.0.0-alpha2 (checked 2026-09-22):** `AgentTemplate` byte-identical to alpha1; `Harness`
  gains `spec.compaction` (`tokenThreshold`, `compactionInterval`, `eventRetentionSize`,
  `overlapSize`, `summarizer{modelConfigRef, promptTemplate}`) — context compaction, a
  runtime-level policy that lands where we would expect it. Every *nowhere* row above still
  stands.
- **v1.0.0-alpha3 and alpha4 (checked and adopted 2026-09-26):** schema changes are additive —
  `AgentTemplate` gains `outputSchema`/`outputSchemaFrom` (a JSON output contract for the root
  agent), `Harness` status gains a required `capabilities.structuredOutput`, and ModelConfig and
  ModelProviderConfig gain a Mistral provider. The `AgentInstanceService` protos are
  byte-identical, so the broker is unchanged; Substrate stays 0.2.0-beta5. alpha4 also serves each
  instance over HTTP JSON-RPC ([kagent#2933](https://github.com/kagent-dev/kagent/pull/2933)), but
  with A2A v1 method names (`SendMessage`, `SubscribeToTask`), so it does not replace our
  `message/send` bridge, which the harness contract and ARC conformance are written against. It
  moves task execution into the runtimes behind a gRPC TaskStore
  ([kagent#2939](https://github.com/kagent-dev/kagent/pull/2939)) by editing the initial
  database migration in place: an upgraded cluster needs a fresh kagent schema (lane doc,
  "Upgrading between kagent 1.0 pre-releases"). And it reserves a dispatch per instance: when
  the instance's runtime cannot take input yet it refuses the send as `KAGENT_SEND_NOT_ACCEPTED`
  (a retry hint in the gRPC ErrorInfo) instead of waiting. The bridge sends again until the
  router's ready timeout, which is safe because the input never reached the agent. Found in
  a full e2e-fast run, where 24 of a 30-conversation burst came back 503. Every *nowhere*
  row above still stands.
- **v1.0.0-alpha16 with Substrate 0.6.0-alpha3 (adopted 2026-10-20):** the group rename, the
  `Agent` kind, Sessions in place of AgentInstances, `tokenPassthrough`, and the CLI install, as
  summarised at the top. The schema needs a clean database, so the dev cluster is rebuilt rather
  than upgraded. The per-agent BYO configuration and replica count are still *nowhere*.
- **v1.0.0-alpha17 (adopted 2026-10-23, Substrate unchanged at 0.6.0-alpha3):** no CRD or
  SessionService change. Actors now authenticate to the control plane with Substrate-issued
  JWTs: the runtime sends a placeholder bearer and Substrate's egress swaps in the actor's
  token, so arc-kagent-bridge moved to the alpha17 kagent Go module (which does this itself), and
  controller and runtime must upgrade together, with old snapshots recreated (the dev cluster is
  rebuilt). The ADK runtime turns its built-in bash and file-search tools on by default;
  `install-kagent-v1.sh` turns both off (`config.runtimeDefaults.builtinTools`), so a Declarative
  agent has only the tools its ToolBindings grant.
- **v1.0.0 with Substrate 1.0.0 (adopted 2026-11-11):** the GA release; the API stays
  `api.kagent.dev/v1alpha3`. What moved under this platform:
  - **A2A-Version is required.** kagent's A2A server (a2a-go 2.7) reads a call without the
    `A2A-Version` header as 0.3 and refuses v1.0's methods as VersionNotSupported. The session
    router's gRPC bridge, arc-kagent-bridge's calls to its harness and the ARC-13 probe now send
    `A2A-Version: 1.0`. Before the fix every kagent send failed with "requested 0.3, served 1.0".
  - **byo config arrives as a bootstrap bundle.** The actor gets `KAGENT_BOOTSTRAP_JSON` instead
    of `KAGENT_CONFIG_JSON` and `KAGENT_AGENT_CARD_JSON`; arc-kagent-bridge fetches the bundle with
    kagent's `config.MaterializeFromBootstrap`, as kagent's byo example does.
  - **Substrate serves WorkerPool as `ate.dev/v1`** only (the schema is unchanged from v1alpha1).
  - **SessionService:** `SuspendSession` and `ResumeSession` are gone (`RevertSession` restores a
    crashed runtime), and `Session.agent` is an `AgentProvenance` (ref + uid). The broker uses
    neither.
  - The `grafana-mcp` subchart is gone from kagent's chart; `ModelConfigRef` may name another
    namespace; byo images are still digest-pinned and an AgentTemplate still takes only
    RemoteMCPServer tools.
  - The database moved from one edited initial migration to numbered ones (000002, 000003), but
    000001 itself changed since alpha17, so the dev cluster was built fresh, not upgraded.
  - Gated on kind: M4b, M15, M23a, M24 (burst) and M33; the full e2e-fast lane; and the OCM
    fleet lane's 27 fleet specs (M23–M23g, the EU spoke on Substrate 1.0.0).
