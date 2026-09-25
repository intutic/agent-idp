# Deferred work, and what would un-defer it

Everything here was considered and consciously left out. The point of this file is the
**Trigger** column: a deferral without a checkable condition is just something forgotten
slowly. Two items below had already had their trigger fire before anyone noticed, which is
why the file exists.

Re-read this at each milestone exit. An item whose trigger has fired is either work or a
decision — never a shrug.

The four trigger-gated items were evaluated against the code on 2026-09-22 —
[trigger-gated-evaluation.md](trigger-gated-evaluation.md). Two of them turned out to hide API
fields the platform accepts and does not enforce (`Tenant.spec.isolationMode: vcluster|cluster`,
`AgentSession.spec.sandboxRef`), which are defects, not deferrals; that document has the plan, and
the first of them is now enforced (`cluster`, below).

## Done since this file was written

| Item | Trigger | State |
|---|---|---|
| **kagent 0.9.12 → 0.10.1** | "pin-review at M15 exit" — **fired** | **Done** (`90b8510`). v0.10.1 still serves `v1alpha2` as storage, so it was a version bump, not a migration; M4/M13/M20 pass 6/6 against it. |
| **v1beta1** | "post-plan" — plan complete at M25 | **Done** (`c8614b7`), promoted in place with no conversion webhook — the API is field-identical and there were no releases to stay compatible with. Four upgrade constraints found live are in [docs/migration/v1alpha1-to-v1beta1.md](../migration/v1alpha1-to-v1beta1.md). It also surfaced a missing drift gate (`check-webhook-sync.py`) and an admission bug (`371e158`: validators read a lagging cache). |
| **vcluster hard multi-tenancy** → **`Tenant.spec.isolationMode: cluster` on OCM** | the re-evaluation the register asked for, done 2026-09-22 | **Done as `cluster`, not vcluster** (M23b). A tenant in `cluster` mode names a reserved OCM ClusterSet; its agents are admitted only when placed there, the hub places them only onto members claiming `tenant.agentidp.io=<name>`, every other agent is kept off those clusters by the same claim selector, and the Tenant reports its reserved clusters. `vcluster` is gone from the enum for good: a reserved spoke is stronger isolation than a virtual control plane inside a shared cluster. Detail in [trigger-gated-evaluation.md](trigger-gated-evaluation.md#1-vcluster-hard-multi-tenancy). |
| **SGLang serving backend** | the user chose to build it ahead of its trigger, 2026-09-23 | **Done** (M8b). `ModelPool.spec.serving.engine: vllm | sglang` (Standalone only; CEL refuses it with RayService), `pkg/backends/sglangstandalone` mirroring the vLLM builder's shape so an engine switch updates the one Deployment in place, and both Standalone builders now honour `spec.hardware` for GPUs. SGLang has no arm64 CPU image, so the kind lane cannot run its tokens; the evidence lane is one GKE Spot L4 (see [live-gke-lanes.md](../lanes/live-gke-lanes.md)). Also found and fixed: `make e2e-fast` never skipped the `[nightly]` specs. |
| **Per-AgentSession sandbox claims** | the user chose to build it ahead of its trigger, 2026-09-23 | **Done** (M5b). `ManagedAgent.spec.sandbox.scope: agent | session`: with `session`, the operator claims one sandbox per `AgentSession` from the agent's pool, anchors its TTL to the session's last metered activity, releases it when the session ends, and a **session router** next to the gateway's ext-proc sends each request to its own session's pod (the gateway picks an upstream before the body — and the contextId — is read, so the second hop is where routing has to happen). `sandbox.warmReplicas` sizes the per-agent pool for it. Shared-pool sessions inherit the pool's fixed template (no guardian/tools env), warned at admission. |
| **kagent v1alpha3 (`Agent` → `AgentTemplate` + `Harness`)** | the user chose to build it ahead of GA, 2026-09-23 | **Done as an opt-in path** (`KAGENT_API_VERSION=v1alpha3`), default still kagent 0.10.x. kagent 1.0 runs agents as Agent Substrate actors reached over A2A gRPC via an `AgentInstance` per conversation — so the operator creates one instance per `AgentSession` and the session router bridges JSON-RPC to gRPC. A Custom harness is refused honestly on that path. Default switch still needs Substrate everywhere and an Agent Runtime Contract decision; see [kagent-v1-mapping.md](kagent-v1-mapping.md). |
| **Collector-level per-tenant sampling** | the user chose to build it ahead of its trigger, 2026-09-24 | **Done** (M16b). The premise of the wait was wrong: `samplingPercent` was enforced nowhere — usage-ingest refused to drop billing rows (rightly) and no export path existed, so the field was an inert no-op. Now the operator renders the OpenTelemetry Collector's config (`pkg/metering/otelconfig`): every span still reaches usage-ingest unsampled, and agents whose TelemetryPolicy sets `export.target: OTLP` also have their spans routed to `export.endpoint` through a probabilistic sampler at `samplingPercent` — one routing row per agent, one pipeline per distinct (endpoint, percent), not the per-tenant pipelines D17 rejected. A collector restart on config change is what pins the running collector to the rendered config. The webhook warns when `samplingPercent` is set without an OTLP export, since it then does nothing. |

## Do when the trigger fires, not before

| Item | Trigger | Why wait |
|---|---|---|

## Not building

| Item | Reason |
|---|---|
| **Milvus / KAITO memory backends** | Registry stubs stay stubs. `test/crds/README` forbids vendoring an upstream's CRDs before graduation, and KAITO now has evidence on top of the rule: we proved v0.12.0 silently ignores a declared embedder ([kaito#2365](https://github.com/kaito-project/kaito/issues/2365), fix PR [#2366](https://github.com/kaito-project/kaito/pull/2366) still open, and the local-model path is still broken). A provider that cannot guarantee which model embedded the data cannot back a governed MemoryBinding. |
| **OpenMeter / Lago billing exporters** | **Built 2026-09-25 (M9b).** `TelemetryPolicy.spec.billing{exporter openmeter\|lago, endpoint, credentialSecretRef, subjectFrom, meters}` — its own section, not an overload of `export.target` (that is an observability export). The operator resolves each agent's subject (agent → Tenant → `spec.billingAccountRef`, finally load-bearing; or the tenant name), projects every policy's token into the `billing-credentials` Secret usage-ingest mounts, and reports `BillingReady` on the policy (False/`NoBillingAccountRef` names the agents whose rows stay unexported). usage-ingest keeps an `exported_at` outbox on `usage_events` and posts unexported billing-authoritative rows in batches — CloudEvents to OpenMeter, `events/batch` (≤100, 422 → single posts) to Lago — marking rows only after acceptance, so a restart re-posts at most a batch under the same idempotency keys; retention never deletes an unexported billed row. The operator's own `sandbox_seconds` meter is written for real (one row per running sandbox per minute). OpenMeter's OSS repo now lives under Kong; the wire format is unchanged. |
| **ML-based anomaly models** | M24 is deterministic by design — EWMA plus z-score, with every flag explainable from the numbers that produced it. In a governance product an unexplainable flag is worse than no flag. |
| **REST/gRPC API server + console** | Proprietary tier. `AgentCard` covers the in-cluster read side. |
| **Argo Events** | M19 needs Workflow CRs plus suspend/resume, which Argo Workflows provides directly. |
| **UTCP** | No adoption evidence across four research sweeps. Revisit only on evidence, not on a spec's existence. |
| **Pause/resume via CRIU** | Verified 2026-09-25 against agent-sandbox v0.5.5 and v1.0.3: memory-preserving pause stays upstream-blocked — the only snapshot/restore agent-sandbox offers is GKE's `podsnapshot.gke.io` (Python client, one cloud), its tracker carries no CRIU work, and Kubernetes' `ContainerCheckpoint` has no restore. Kagent-run agents on the default path get Substrate's own golden snapshots instead. **Filesystem-preserving pause is built** (M5c): `spec.sandbox.hibernation: Suspend` sets the Sandbox `operatingMode: Suspended` at the idle deadline (pod gone, Service and `spec.sandbox.workspace` PVC kept, phase `Hibernated`), and the first request through the gateway resumes it (503 + Retry-After until Ready). Trigger for the memory-preserving half: a CRIU-backed checkpoint/restore in agent-sandbox or Kubernetes. |
