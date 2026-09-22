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
`AgentSession.spec.sandboxRef`), which are defects, not deferrals; that document has the plan.

## Do now

| Item | Trigger | State |
|---|---|---|
| **kagent 0.9.12 → 0.10.1** | "pin-review at M15 exit" — **fired** | Ready. Verified 2026-09-22: v0.10.1 still serves `v1alpha2` as its storage version, identical to our vendored CRDs, so this is a version bump and not an API migration. New kinds appear (`SandboxAgent`, `AgentHarness`) but nothing we build requires them. |
| **v1beta1 + conversion webhooks** | "post-plan" — plan complete at M25 | The highest-value product item left. `v1alpha1` tells every prospective adopter the API will break them, and it blocks the CNCF path. M25's Agent Runtime Contract was written as this work's input. Large: storage version, hub/spoke types, conversion webhook per kind, a storage-migration story for existing objects. |

## Do when the trigger fires, not before

| Item | Trigger | Why wait |
|---|---|---|
| **kagent v1alpha3 (`Agent` → `AgentTemplate` + `Harness`)** | kagent v1.0.0 **stable**, not alpha | The original note called this "v0.10/v1alpha3" and conflated two things. v1alpha3 does not exist in v0.10.x; it arrived in `v1.0.0-alpha1` (2026-09-18) together with a kind restructure — `agents.yaml` is gone, replaced by `agenttemplates.yaml` and `harnesses.yaml`, all at `v1alpha3` storage. Migrating onto a four-day-old alpha would mean tracking churn we do not control. Note our own [kagent#2884](https://github.com/kagent-dev/kagent/issues/2884) asks them to document the BYO contract we reverse-engineered from 0.9.x — their answer may change this shape again. |
| **SGLang serving backend** | A workload vLLM cannot serve at acceptable throughput | `ModelPool.spec.serving.mode` is an enum (`RayService`, `Standalone`); adding a backend is an enum value plus a builder, so the cost of waiting is near zero. TGI is fading and Ollama adds little over the Standalone vLLM path we already run. |
| **Per-AgentSession sandbox claims** | Sessions become a hot path (claim latency shows up in a real measurement) | `AgentSession.sandboxRef` already models the binding; what is missing is the warm-pool rework behind it. Nothing in scope needs it yet. |
| **vcluster hard multi-tenancy** | A tenant requires isolation that namespaces plus OCM placement cannot give | This is a **decision before it is code**: M23 put each tenant's agents on jurisdiction-matched OCM spokes, which may already be the isolation story. Re-evaluate the requirement before building anything. |
| **Collector-level per-tenant sampling** | Ingest-side sampling proves insufficient at real volume | `TelemetryPolicy.spec.analytics`/export already applies `samplingPercent` at first-party ingest (D17). A second mechanism means one policy with two places to be wrong. |

## Not building

| Item | Reason |
|---|---|
| **Milvus / KAITO memory backends** | Registry stubs stay stubs. `test/crds/README` forbids vendoring an upstream's CRDs before graduation, and KAITO now has evidence on top of the rule: we proved v0.12.0 silently ignores a declared embedder ([kaito#2365](https://github.com/kaito-project/kaito/issues/2365), fix PR [#2366](https://github.com/kaito-project/kaito/pull/2366) still open, and the local-model path is still broken). A provider that cannot guarantee which model embedded the data cannot back a governed MemoryBinding. |
| **OpenMeter / Lago billing exporters** | `TelemetryExportSpec` already has the seam (`UsageIngest`, `OTLP`). Building exporters with no consumer is speculative surface; add one when a deployment needs it. |
| **ML-based anomaly models** | M24 is deterministic by design — EWMA plus z-score, with every flag explainable from the numbers that produced it. In a governance product an unexplainable flag is worse than no flag. |
| **REST/gRPC API server + console** | Proprietary tier. `AgentCard` covers the in-cluster read side. |
| **Argo Events** | M19 needs Workflow CRs plus suspend/resume, which Argo Workflows provides directly. |
| **UTCP** | No adoption evidence across four research sweeps. Revisit only on evidence, not on a spec's existence. |
| **Pause/resume via CRIU** | Blocked upstream. **Not independently verified** — taken from the original plan note; confirm before acting on it either way. |
