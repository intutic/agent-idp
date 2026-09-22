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
| `provider`, `model`, `baseUrl` | `provider` (enum: OpenAI, Anthropic, AzureOpenAI, Ollama, Gemini, …), `model`, `openAI.baseUrl` | Direct. Our LiteLLM-fronted routing is `provider: OpenAI` + `openAI.baseUrl`, exactly as today |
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
| `Harness.claude`, `Harness.codex` — real Claude Code and Codex runtimes | `images/harness-claudecode` — a demo, and documented as one | **Adopt theirs at GA.** Ours exists to prove the contract, not to be a coding agent |
| `substrate.workerPoolRef`, `snapshotPolicy`, "resume from golden snapshot" | agent-sandbox `SandboxWarmPool` + `SandboxClaim` (M5) | Two warm-pool systems. Ours is a Kubernetes SIG project with a RuntimeClass story (gVisor/Kata); theirs is kagent-internal. **Keep ours for sandboxed agents; do not run both for one agent** |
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
- **At v1.0.0 GA:** implement (a): `pkg/kagent` grows `BuildHarness` and `BuildAgentTemplate`,
  `BuildDeclarativeAgent`/`BuildBYOAgent` retire, `KAGENT_VERSION` bumps, CRDs re-vendor, and
  M4/M13/M20 plus the M25 conformance gate run against it. Two slices, as the register says.
- **Item 2 of the trigger-gated plan (per-session claims):** does *not* wait on kagent — see the
  corrected overlap row; `isolateSessions` is a different layer.
- **v1.0.0-alpha2 (checked 2026-09-22):** `AgentTemplate` byte-identical to alpha1; `Harness`
  gains `spec.compaction` (`tokenThreshold`, `compactionInterval`, `eventRetentionSize`,
  `overlapSize`, `summarizer{modelConfigRef, promptTemplate}`) — context compaction, a
  runtime-level policy that lands where we would expect it. Every *nowhere* row above still
  stands.
