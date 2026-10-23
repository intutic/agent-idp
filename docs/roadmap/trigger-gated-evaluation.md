# The trigger-gated items: are they worth building, and how

Written 2026-09-22 against the code as it stands, not against the register's one-line
summaries. Each item below was checked in two places — what the API already promises, and what
the controllers actually do — and that comparison changed the verdict on two of them.

The organising question is the project's own rule: **the platform must never accept a
declaration it does not enforce.** It is why `kaito-rag` stays a stub. Applied here, it turns
two "deferred" items into two overdue fixes.

## Summary

| Item | Verdict | Why, in one line |
|---|---|---|
| vcluster hard multi-tenancy | **Fix the API now; build `cluster` on OCM; drop `vcluster`** — both done 2026-09-22 | `Tenant.spec.isolationMode` accepted `vcluster` and `cluster` and delivered a namespace either way; `cluster` is now a reserved OCM ClusterSet plus claim, exclusive both ways |
| Per-session sandbox claims | **Fix the dead field now; build per-session as opt-in** | `AgentSession.sandboxRef` is never set; every session of an agent shares one sandbox filesystem |
| kagent v1alpha3 | **Prepare now, migrate at v1.0.0 GA** | Their new `Harness` kind converges on our Agent Runtime Contract — an alignment opportunity, still alpha |
| SGLang backend | **Wait; trigger clarified** | No workload asks for it; the Standalone builder is vLLM-coupled in six places, so it is a real slice when needed, and near-free to defer |

---

## 1. vcluster hard multi-tenancy

### What the API says today

```go
// +kubebuilder:validation:Enum=namespace;vcluster;cluster
// +kubebuilder:default=namespace
IsolationMode string `json:"isolationMode,omitempty"`
```

### What the controllers do with it

One thing: the ManagedAgent webhook denies `sandbox.runtime=runc` when the mode is anything
other than `namespace`. That is the entire enforcement. A tenant that declares
`isolationMode: cluster` — a claim a regulated customer would make deliberately, and audit —
gets exactly the same namespace as one that declares nothing.

This is the KAITO problem in our own API. It is not a deferral; it is a defect.

### Who this is for

- **Regulated tenants** (financial, health, public sector) who must show a control boundary
  stronger than a Kubernetes namespace: separate API server, separate etcd, separate RBAC root.
- **Hostile-tenant SaaS**, where one tenant's agent must not be able to reach another's even
  through a misconfigured NetworkPolicy or a CRD-level escalation.

Evidence of demand: none recorded from a customer. Evidence that the shape is wanted: the
enum was designed in at M0 and the CNCF draft leads with "which agents can touch customer
data, and where do they run?" — a question this field is supposed to answer.

### The re-evaluation the register asked for

M23 changed the calculus, as predicted. Each tenant's agents can already be **placed onto a
dedicated OCM spoke cluster** by jurisdiction. (Why the fleet runs on OCM rather than Karmada is
recorded in [fleet-substrate-decision.md](fleet-substrate-decision.md).) A spoke is a whole cluster — stronger isolation
than vcluster offers, using machinery that exists and is gated. So:

- `cluster` mode is **mostly built**. What is missing is the binding: a tenant in `cluster`
  mode must have its agents placed on a spoke reserved for that tenant, and the webhook must
  refuse an agent for such a tenant that has no `spec.placement`.
- `vcluster` mode sits *between* namespace and cluster and now has no job. It would add a
  vcluster operator, per-tenant control planes, a second placement mechanism, and a kubeconfig
  hand-off, to deliver less than a spoke does. **Drop it from the enum.**

### Plan

**Phase 0 — stop lying — DONE 2026-09-22**
- Done as a CRD enum change rather than a webhook rule: the enum is now `namespace` only, so the
  API server itself rejects the others — `spec.isolationMode: Unsupported value: "cluster":
  supported values: "namespace"` — with no webhook in the path to fail open. The type's doc
  comment explains why the values left and which one returns.
- Gate: envtest proves `cluster` and `vcluster` are both rejected; confirmed against the live
  cluster as well. The webhook's runc-denial branch stays, dormant, for Phase 1.

**Phase 1 — make `cluster` real on OCM — BUILT 2026-09-22 (M23b)**

What shipped, and where it differs from the sketch above:

- **API.** `isolationMode` is `namespace | cluster`. `cluster` requires `spec.placement.clusterSet`
  (a CEL rule on the CRD; the reverse — placement without cluster mode — is refused too). The
  Tenant reports `status.reservedClusters` and a `ClusterIsolationReady` condition.
- **The reservation is a ClusterSet *and* a claim, and it is exclusive both ways.** A reserved
  spoke lives in its own ClusterSet (`tenant-<name>`), never in the shared `agentidp-fleet`, and
  additionally claims `tenant.agentidp.io=<name>`. The set is the hub administrator's
  declaration, the claim is the spoke's own; the hub places only where both agree. The sketch
  had only the first direction (the tenant's agents go only to its spokes). The second is the
  one a regulated customer actually cares about — *nobody else's* agent lands on their spoke —
  and it comes for free from the placement engine: every non-isolated agent's Placement now
  carries `tenant.agentidp.io DoesNotExist`, so a shared spoke that is accidentally moved into a
  tenant's set still selects nothing for anyone but that tenant.
- **Webhook.** An agent of a `cluster` tenant with no `spec.placement` is denied, and the
  message says exactly what to write. Placement into any other ClusterSet is denied. Any other
  tenant's agent naming a reserved ClusterSet is denied, and the `tenant.agentidp.io` claim is
  refused by hand from anyone — it is set from the tenant, like the jurisdiction claim. One
  deliberate exception: on a cluster whose own `ClusterClaim tenant.agentidp.io` names the
  tenant, the unplaced agent is admitted — that is what the hub's propagated copy looks like
  arriving on a reserved spoke that runs the full chart, webhooks included. The runc denial that
  sat dormant since Phase 0 is live again for these tenants.
- **Controller.** `reconcilePlaced` adds the tenant requirement (or its `DoesNotExist` twin) to
  every agent Placement and fails an agent (`ReservedClusterSetMismatch`) whose Tenant moved
  to a different ClusterSet after admission, rather than placing around it. `TenantReconciler`
  keeps a *reservation* Placement per cluster-isolated tenant in the operator's namespace,
  selecting every member of the set that claims the tenant, and folds its decisions into the
  Tenant's status — so "which clusters are mine" is read on the Tenant, before the first agent
  exists, and turns False the moment the fleet stops agreeing. Decisions are polled at the same
  30s cadence as agent placements: a watch on an OCM kind would keep the manager from starting
  on clusters without OCM.
- **Not done: the author "only names the tenant".** The agent still writes
  `spec.placement.clusterSet` (the Tenant's). Defaulting it would silently flip an agent from
  "runs here" to "runs on a fleet", and the denial message hands over the exact line to add. The
  hub fills in the claim; that is the part nobody should write by hand.
- **Fleet lanes.** Both bootstraps gain a third spoke, `agentidp-spoke-acme`, in ClusterSet
  `tenant-acme`, claiming `tenant.agentidp.io=acme` — and, on purpose, jurisdiction `EU` like
  the shared EU spoke, so the gate proves the tenant claim rather than the jurisdiction is what
  keeps them apart. `RESERVED_TENANT` renames it.
- **Gate** (`test/e2e/m23b_cluster_isolation_test.go`, skipped unless the reserved ClusterSet
  exists): the Tenant reports the reserved spoke before any agent exists; the unplaced and
  the misplaced agent are denied; another tenant's agent naming the reserved set is denied;
  the tenant's agent lands only on the reserved spoke and never on the shared EU spoke it also
  matches by jurisdiction; deletion withdraws it. **Kind fleet lane, 2026-09-22: 5/5, with the
  M23 gate still 4/4 alongside it (146s together)** — the reserved spoke and the shared EU spoke
  both claim `EU`, and the agent reached only the reserved one. **GKE fleet lane, same day: 5/5 in 51s** on
  hub + EU spoke + reserved spoke in real regions (`SPOKES` overridden to the three the gate
  needs; the quota had exactly 6 free vCPUs) — see
  [live-gke-lanes.md](../lanes/live-gke-lanes.md#m23b--cluster-isolation-on-the-same-lane-2026-09-22).

**Not doing:** vcluster. Revisit only if a customer needs per-tenant control planes *within*
one cluster for a reason a spoke cannot meet (cost of a spoke per tenant is the likely one —
and at that point the answer may be vcluster-*as*-a-spoke, which OCM supports, not a third
isolation mechanism).

---

## 2. Per-AgentSession sandbox claims

### What the API says today

```go
// sandboxRef optionally names the bound SandboxClaim, once one has been assigned.
SandboxRef string `json:"sandboxRef,omitempty"`
```

### What the controllers do with it

Nothing. `SandboxRef` is written by no code path. Every `AgentSession` of a given agent runs in
the **one** `SandboxClaim` the agent owns; sessions share a filesystem and a process tree.

### Who this is for, and whether it matters

It matters exactly when two sessions of one agent belong to **different principals**: a
customer-support agent serving many end users, a coding agent operated by several engineers.
Then a file written during one conversation is readable in the next, and a process left
running by one user is visible to another. For a platform whose sandbox story is "your agent
cannot see what it should not", shared per-agent sandboxes are a real gap — but only for
multi-principal agents, and only if the harness touches disk or leaves state.

**Measure before building.** The reference harnesses are request-scoped and write nothing;
for them, a shared sandbox leaks nothing. The gap is real for `harness-chat`-shaped
runtimes (working directories, tool output on disk) and for any BYO harness that keeps state.

### Plan

**Phase 0 — stop lying — DONE 2026-09-22**
- Removed. The field's own comment now lives in the type as an explanation of its absence, and
  says where the observed claim will go (status, not spec) when Phase 1 lands. Nothing read it,
  so nothing changed behaviour.

**Phase 1 — opt-in per-session isolation — BUILT 2026-09-23 (M5b), ahead of the trigger by the
user's decision.** What shipped, and where it differs from the sketch below:

- **API.** `ManagedAgent.spec.sandbox.scope: agent | session` (default `agent`, byte-identical to
  before), refused without `sandbox.enabled` by a CEL rule; `sandbox.warmReplicas` sizes the
  per-agent pool (0 = cold start). `AgentSession.status` gains `sandboxClaimRef`, `endpoint` and
  uses the long-empty `sandboxID`; a `SandboxReady` condition on the session says
  `SandboxClaimNotReady` / `SandboxClaimReady` / `SandboxReleased`.
- **Who claims.** The operator's `AgentSessionReconciler` — not the ext-proc broker — creates
  `<session>-sandbox` against the agent's pool with a controller ownerRef to the session, so GC
  releases it; the ext-proc stays a get-or-create broker with the RBAC it had. The agent-level
  facet keeps the pool (template, guardian, tools env) but creates no claim
  (`SandboxClaimsPerSession`) and no agent-level TTL deadline.
- **TTL that actually refreshes.** The claim's `shutdownTime` is anchored to
  `max(creation, status.usage.lastEventTime)` and re-patched under `ttlFieldManager` when it moves
  forward by a heartbeat — the first place the operator refreshes a sandbox deadline on activity
  (the agent-level claim still bootstraps once). A passed deadline ends the session.
- **Routing: a session router, not per-session routes.** The sketch offered a headless Service
  plus host rewrite or one Service per claim. Neither fits agentgateway: it picks the upstream at
  the header phase and the contextId is in the body, and whether it honours `clear_route_cache`
  is unverified. So the ext-proc stamps `x-agentidp-session` and (new) `x-agentidp-agent` at body
  phase, and a **session router** — an HTTP reverse proxy in the ext-proc pod (`pkg/sessionrouter`,
  `:8080`) — is the upstream for every session-scoped agent. It looks the session up, waits a
  bounded 20 s for a cold claim, proxies to `status.endpoint` (each Sandbox already has its own
  headless Service FQDN), answers 503 + `Retry-After` while starting, and **410 once the session
  ended** — it never re-claims, so a client cannot silently continue an old conversation in a fresh,
  empty sandbox. Sandbox NetworkPolicies already admitted the operator namespace, so no policy
  change on the sandbox side.
- **Decided since.** A shared pool's template is fixed (no guardian, no `TOOL_*` env), so admission
  refuses `sandbox.warmPool` together with guardrails, tools, a model or per-session scope
  (Slice A2, 2026-09-24) instead of warning. An expired contextId answers 410 by design: re-claiming
  would hand a client an empty sandbox under an id it believes stateful. The TTL anchor advances on
  LiteLLM-attributed usage and on the router's `platform.agentidp.io/last-activity` stamp, so an
  unattributed session that is still talking stays alive (Slice E).
- **Gate** (`test/e2e/m5b_session_sandbox_test.go`): a Custom harness-echo agent with
  `scope: session` reports `SandboxClaimsPerSession` and has no agent-level claim; two contextIds
  through the gateway are answered by two different pods (harness-echo now reports its hostname in
  `metadata.servedBy`); a second turn is sticky; ending a session releases its claim and the router
  answers 410; deleting the agent takes every session, claim, pool and template with it.
  **Kind lane, 2026-09-23: 4/4 in 13 s** — two contextIds, two pods, sticky second turn, 410 after
  the end. Two things the first runs caught: the operator's AgentSession reconciler had no
  `Applier` wired in `cmd/main.go` (the router reported "session has no sandbox yet" — honest,
  and exactly the message a misconfigured install should see), and a sandbox pod without the
  guardian sidecar cannot reach the dev cluster's mockllm at all (its NetworkPolicy admits
  guardian-injected pods only) — the gate now provisions the default GuardrailPolicy like M15/M25.

**Trigger to start Phase 1 (as originally set):** a multi-principal agent with a stateful harness
— or the first customer who asks the question. Overridden by the user on 2026-09-23.

*Correction, 2026-09-22 (later the same day):* the kagent spike had added "and kagent's
`isolateSessions` (#2504) has landed" to this trigger, reading it as per-session runtime
isolation. It is not. Read from the merged PRs (#2153 Go, #2504 Python), `isolateSessions` is a
per-tool flag on `tools[].type: Agent` that mints a fresh A2A `context_id` for **each call a
coordinator makes to a sub-agent**, so parallel fan-out does not pile into one session. Same
word, different layer: it isolates the *caller's* conversation with a sub-agent, not the
sub-agent's *filesystem or process* across principals — which is what a per-session
SandboxClaim is for. Nothing in it changes our design or waits on their release; the gate is
back to the two triggers above.

---

## 3. kagent v1alpha3 (`Agent` → `AgentTemplate` + `Harness`)

### What changed upstream

Verified against `v1.0.0-alpha1` (2026-09-18): `agents.yaml` is gone. In its place:

```
AgentTemplate.spec: description, modelConfig, plugins, promptTemplate, skills,
                    systemPrompt, systemPromptFrom, tools
Harness.spec:       allowedAgentTemplates, byo, claude, codex, env, kagent,
                    substrate, workload
```

`Harness` — "a reusable runtime and its infrastructure policy" — with first-class `byo`,
`claude` and `codex` runtimes, is the abstraction this project spent M25 specifying as the
Agent Runtime Contract, and the split into template-vs-runtime is the split `ManagedAgent`
already makes between `spec.harness` and everything else.

### Why this is more than a version bump

- **Alignment.** kagent is converging on our model. Our RFC [kagent#2884](https://github.com/kagent-dev/kagent/issues/2884)
  asks them to document the BYO contract; their `Harness.byo` is that contract's home. The
  right move is to engage on the design while it is alpha, not to adopt it after.
- **Surface reduction.** If kagent's `Harness` can carry what `pkg/kagent` renders today, the
  adapter shrinks. If it cannot (governance hooks, our gateway, SPIFFE), the delta is exactly
  the list of things we should be proposing upstream.
- **Risk.** It is four days old and alpha. Building against it means tracking churn we do not
  control. Every argument for waiting in the register still holds.

### Plan

**Now — a mapping spike, no code — DONE 2026-09-22**, output in
[kagent-v1-mapping.md](kagent-v1-mapping.md); the asks it produced are posted on
[kagent#2884](https://github.com/kagent-dev/kagent/issues/2884#issuecomment-5781031293).
The spike also flagged kagent's `isolateSessions` as the same feature as item 2; that was a
misread, corrected under item 2's trigger — it is per-call A2A session isolation for sub-agent
tools, and item 2 no longer waits on it.

The original plan for the spike, kept for the record:
- Table: every field `pkg/kagent` renders into `Agent`/`ModelConfig` → its v1alpha3 home
  (`AgentTemplate`, `Harness`, or nowhere). The "nowhere" rows are the upstream asks.
- Compare `Harness.byo` with ARC-1…8. Where they agree, say so on #2884; where they differ,
  that is the substantive comment to leave.
- Decide, and record: on GA, do we (a) keep our `ManagedAgent.spec.harness` and render a
  kagent `Harness` from it, or (b) let a `ManagedAgent` reference a kagent `Harness` directly?
  (a) preserves the contract as ours; (b) reduces surface but makes kagent's API ours by proxy.
- Output: `docs/roadmap/kagent-v1-mapping.md`. Cost: a day.

**Built 2026-09-23, ahead of GA by the user's decision — as an opt-in path, default unchanged.**
Reading the alpha2 controller (not just its CRDs) changed the premise: kagent 1.0 has no per-agent
Deployment or Service at all — agents are Agent Substrate actors in a gVisor worker pool, and a
client invokes one over A2A **gRPC** on the kagent controller after creating an `AgentInstance`
that *is* the conversation. So the migration was never a builder rewrite. What shipped (the
v1alpha2 half was removed on 2026-10-23):

- `KAGENT_API_VERSION=v1alpha2|v1alpha3` (chart `kagent.apiVersion`); every kagent GVK and builder
  is version-parameterised and v1alpha2 stays byte-identical. Also wires `KAGENT_NAMESPACE`, a
  field declared for two milestones and never set.
- v1alpha3 rendering per decision (a): one `Harness` (kagent's digest-pinned ADK image, the
  Substrate worker pool, the snapshot location — all operator settings a ManagedAgent cannot
  supply) admitting exactly one `AgentTemplate`. Readiness is the template's status entry for that
  harness. A Custom harness was refused as `KagentBYOContractIncompatible` — their byo runtime
  (gRPC :80, `/readyz` :8081, no env credentials) cannot run an Agent Runtime Contract image. It
  now runs in agent-sandbox instead, and the harness facet reports `SandboxRequiredOnKagentV1`.
- **One `AgentInstance` per `AgentSession`**, brokered by the operator over gRPC and deleted under
  a finalizer, and the **session router bridges** the v0.3 `message/send` JSON-RPC to A2A v1.0
  gRPC against it — the same router item 2 built, which is why item 2 came first. Through our
  gateway a kagent-1.0 agent looks exactly like every other agent (gateway URL, AgentCard, ARC-3).
- Vendoring: envtest keeps the last CRD of a given name, so the two names both charts ship are
  generated as merged multi-version test CRDs (`hack/vendor-kagent-crds.sh`).
- Lane: `CLUSTER_NAME=agentidp-kagent-v1 KAGENT_API_VERSION=v1alpha3 hack/kind/bootstrap.sh`
  (Substrate + kagent 1.0.0-alpha2 via `hack/kind/install-kagent-v1.sh`), gate
  `test/e2e/m4b_kagent_v1_test.go` (`make e2e-fast` (M4b)). **Ran 2026-09-23, 4/4:** the template is
  Ready in ~40 s; a Custom harness is refused; through our gateway `message/send` on two contextIds
  gets two `AgentInstance`s and the mockllm echo back, and ending a session deletes its instance
  (410 afterwards); the Agent Runtime Contract checker passes every MUST (ARC-1..6) against the
  kagent-1.0 agent, and after a router fix the two SHOULDs too. What the lane found — Substrate's
  beta certificate APIs, a WorkerPool per agent namespace, the instance owning the contextId, unary
  `SendMessage` returning an empty Task, credential injection working over plain HTTP, and mockllm
  needing real SSE because the Go ADK streams — is in [kagent-v1.md](../lanes/kagent-v1.md).
- Not done, deliberately: making v1alpha3 the default (Substrate on every cluster and M23 spoke,
  per-namespace credential policies, and an ARC decision on a gRPC binding without env
  credentials), streaming through the bridge, and per-session metering attribution for
  Substrate actors — see the mapping doc's recorded gaps. Do not skip GA for an RC still holds
  for the *default*; the opt-in path re-vendors at each alpha with one script.

---

## 4. SGLang serving backend

### What exists

`ModelPool.spec.serving.mode` is `RayService | Standalone`. The Standalone builder is
vLLM-specific in six places — `--kv-cache-memory-bytes`, `/dev/shm` sizing, the model-load and
JIT assumptions the comments document from live failures. The RayService path is Ray Serve LLM,
whose engine is vLLM. SGLang is therefore not a config value away; it is a third builder.

### Who it is for

Production GPU serving where SGLang's RadixAttention prefix caching or its structured-output
performance beats vLLM for a specific workload — chat with long shared system prompts, or heavy
JSON-constrained generation. Real, but workload-specific; nobody here has that workload today.

### Plan

**Trigger, made concrete:** a `ModelPool` whose stated latency or throughput target the vLLM
path cannot meet in a measured run. Not "SGLang exists", not a benchmark blog post.

**Built 2026-09-23 (M8b), ahead of the trigger by the user's decision.** What shipped, and
where the sketch below was wrong:

- `serving.engine: vllm | sglang` on `ModelPoolServing`, default `vllm`, **Standalone only** — a
  CEL rule refuses it with `RayService` (Ray Serve LLM is vLLM by construction, so an engine
  there would be a lie). `pkg/backends/sglangstandalone` mirrors the vLLM builder's shape and
  keeps the `-standalone` names and `app=` label, so switching a live pool's engine replaces
  the container in place instead of leaving two Deployments behind (envtest proves the switch
  both ways).
- **The "readiness-vs-compilation trap" does not exist for SGLang.** The sketch assumed SGLang
  compiles on first request like vLLM's CPU path. It does not: CUDA graph capture and warmup run
  before the server reports Up, and `GET /ready` answers 200 only then, without inference. So
  the probe is `/ready`, not `/health` (which generates a token per probe by default), and the
  traps are elsewhere: the CUDA build is the plain tag, the CPU engine is the separate amd64-only
  `-xeon` tag, and **no arm64 CPU image exists** — the kind lane on Apple silicon cannot run this
  engine's tokens at all. `--mem-fraction-static` is set explicitly (on CPU it would otherwise be
  sized against the host, vLLM's `--gpu-memory-utilization` problem all over again).
- Both Standalone builders now read `spec.hardware` (`pkg/backends/hardware`: the
  `nvidia.com/gpu` request and the GPU-node toleration) — before this the Standalone path
  ignored the field entirely and only the Ray path honoured it, which is what makes the GPU
  lane possible without a third code path.
- The real count of vLLM-coupled sites was eleven, not six, and three of them were outside the
  builder (`cmd/main.go`, the chart, the ModelPool webhook's gguf message, which claimed every
  mode was vLLM-backed).
- **Found while parameterising the gate:** `make e2e-fast` never skipped the `[nightly]` specs —
  `-ginkgo.focus` matches the whole spec text, which also contains `M8:`, so the 16-minute real
  vLLM round-trip had been running in the fast lane (and in CI) all along. Fixed with
  `-ginkgo.skip='\[nightly\]'`.
- Gate: M8's nightly spec is parameterised by `E2E_SERVING_ENGINE` / `E2E_SERVING_ACCELERATOR`;
  the SGLang variant self-skips off amd64. Live evidence is the GKE lane in
  [live-gke-lanes.md](../lanes/live-gke-lanes.md) — `hack/serving/bootstrap-serving-gke.sh`, one
  Spot L4 in `us-central1` (the only GPU shape the project's quota allows), both engines run
  sequentially on it. **Ran 2026-09-24: both engines served real tokens from Qwen2.5-0.5B on the
  L4** — vLLM Ready in 8 min, SGLang in 13 min (CUDA-graph capture before ready), each answering a
  chat completion with `finish_reason: stop`. The lane also fixed SGLang's GPU container sizing
  (4 CPU / 16Gi could never schedule on a g2-standard-4) and taught the lane profile that a
  ModelPool's artifact onboarding needs Argo Workflows; detail and the quota walls in
  [live-gke-lanes.md](../lanes/live-gke-lanes.md#m8b--both-standalone-serving-engines-on-one-l4-2026-09-24).

---

## Order of work, if all of it is approved

1. **Phase 0 of items 1 and 2** — the two honesty fixes. Hours, no design risk, and they
   remove two places where the API currently promises something it does not do.
2. **Item 3's mapping spike** — a day, and it feeds the open RFC while maintainers are reading it.
3. **Item 1, Phase 1** — `cluster` isolation on OCM. The most customer-legible outcome on this
   list, built almost entirely from existing gated machinery. **BUILT 2026-09-22** — see the
   Phase 1 entry above for what differs from this sketch.
4. **Item 2, Phase 1** — when a multi-principal stateful agent exists.
5. **Item 3 migration** — at kagent v1.0.0 GA.
6. **Item 4** — on its trigger.
