# Kubernetes AI Conformance — self-assessment

**Checklist:** CNCF Kubernetes AI Conformance, `docs/AIConformance-1.37.yaml` in [cncf/k8s-ai-conformance](https://github.com/cncf/k8s-ai-conformance) (the latest at the time of writing, Sep 2026) · **Assessed:** Agent-IDP as of M25 · **Run:** `make ai-conformance`

## What this is, and what it is not

The CNCF program certifies a Kubernetes **platform** — infrastructure, Kubernetes, and the runtime add-ons together — and only one that already passes regular Kubernetes conformance. Agent-IDP is an operator and add-on stack that runs *on* such a platform, so **it cannot be certified by itself**, and this document does not claim that it is. What a platform vendor would need to know is:

1. which requirements Agent-IDP **satisfies itself** when it is installed (it brings the component the requirement asks for),
2. which it **exercises** (it depends on the requirement and proves the platform's implementation works for an agent workload), and
3. which it **leaves to the platform** (accelerator drivers, device plugins, node autoscaling).

Where this document cites evidence, the evidence is an e2e gate in `test/e2e/` that passes on the project's kind lane, or a recorded live GKE run. Requirements that need accelerators cannot be shown on kind; those rows say so rather than marking themselves N/A.

## Requirements

| Requirement | Level | Agent-IDP | Evidence |
|---|---|---|---|
| **networking / `ai_inference`** — Gateway API implementation for inference traffic (weighted splitting, header routing) | MUST | **Satisfies, partially evidenced.** Installs agentgateway (a Gateway API implementation, AAIF-hosted) as the one traffic plane for agent (A2A) and tool (MCP) traffic; every agent is reachable through Gateway API `HTTPRoute`s. Weighted splitting and header-based model routing are agentgateway capabilities that Agent-IDP does **not** exercise yet: its model routing goes through LiteLLM, not Gateway API. | M15 (`M15:`), M21, M22, M25 gates |
| networking / `advanced_inference_ingress` — Gateway API Inference Extension | SHOULD | **Leaves to platform.** Not used; self-hosted models are served through KubeRay/vLLM Services. | — |
| networking / `high_performance_networking` — multi-NIC pods | SHOULD | **Leaves to platform.** | — |
| networking / `disaggregated_inference` — prefill/decode split | SHOULD | **Leaves to platform.** ModelPool serves vLLM through KubeRay, not disaggregated serving. | — |
| **schedulingOrchestration / `gang_scheduling`** — an all-or-nothing gang scheduler runs | MUST | **Satisfies.** Installs Kueue and Volcano; ModelPool's RayService is gang-scheduled by Volcano, ModelBuild Workflows are admitted by Kueue. Validated on kind (structural) and on GKE. | `M12e:` gate; GKE lane (commit 86561f8) |
| **schedulingOrchestration / `cluster_autoscaling`** — autoscaler scales accelerator node groups for pending pods | MUST | **Leaves to platform**, and **exercises** it: a pending gang-scheduled GPU workload is exactly what drives a node-pool autoscaler. Shown on GKE with a T4 node pool (M12), not on kind. | M12 GKE T4 fine-tuning lane (commit 4281834) |
| **schedulingOrchestration / `pod_autoscaling`** — HPA works for accelerator pods, including custom metrics | MUST | **Exercises.** ManagedAgent exposes the scale subresource (`spec.replicas`/`status.replicas`/`status.selector`) so HPA or KEDA can drive agent replicas. No e2e gate drives an HPA against it yet. | `api/v1alpha1/managedagent_types.go` (scale subresource) |
| **observability / `accelerator_metrics`** — per-accelerator utilization and memory | MUST | **Leaves to platform** (DCGM exporter or equivalent). | — |
| **observability / `ai_service_metrics`** — discover and collect workload metrics (Prometheus) | MUST | **Satisfies for its own services.** The operator serves Prometheus metrics (`:8443`); LiteLLM spans flow through an OpenTelemetry collector into per-agent usage metering (calls, tokens, cost), which also feeds anomaly detection (M24). | `M9:`, `M16:`, `M24:` gates |
| **security / `secure_accelerator_access`** — accelerator access mediated by device plugin/DRA | MUST | **Leaves to platform.** Agent-IDP requests GPUs only through resource requests on ModelPool/ModelBuild workloads; it never mounts devices directly. | — |
| security / `workload_sandboxing` — strong isolation from the host kernel for untrusted (agent) code | SHOULD | **Satisfies, with a platform dependency.** Sandboxed agents run in agent-sandbox Sandboxes with a selectable RuntimeClass (`gvisor`, `kata`, `firecracker`), plus default-deny network policy and a guardrail sidecar on model egress; Tenants with a hard isolation mode are denied `runc` at admission. The *strength* of isolation is the RuntimeClass the platform installs: the kind lane has only `runc`, so it proves the wiring, not kernel isolation. | `M5:`, `M11:` gates; ManagedAgent webhook (runc denial) |
| **operator / `robust_controller`** — a complex AI operator with CRDs runs reliably: pods healthy, webhooks working, CRs reconcile | MUST | **Satisfies — this is Agent-IDP.** A controller-runtime operator with 19 CRDs, validating and defaulting webhooks, and reconcilers that converge under chaos (M11's operator-kill drill; M19's workflow survives an operator restart). | The full e2e suite; `M11:`, `M19:` gates |
| accelerators / `driver_runtime_management` | SHOULD | **Leaves to platform.** | — |
| accelerators / `gpu_sharing` | SHOULD | **Leaves to platform.** | — |
| accelerators / `virtualized_accelerator` | SHOULD | **Leaves to platform.** | — |

## Summary

Of the checklist's nine MUST requirements, Agent-IDP **satisfies three itself** (`gang_scheduling`, `ai_service_metrics`, `robust_controller`), **satisfies one partially** (`ai_inference`: the Gateway API plane is there, but weighted and header-based inference routing is unexercised), **exercises two** that the platform must provide (`cluster_autoscaling`, `pod_autoscaling`), and **leaves three** to the platform's accelerator stack. A platform that installs Agent-IDP gains the gang scheduler, the Gateway API traffic plane, and a conformance-grade AI operator; it still needs its own accelerator drivers, device mediation, metrics, and autoscaler.

## Gaps worth closing before a platform vendor relies on this

- **`ai_inference`:** route model traffic for self-hosted ModelPools through Gateway API with weighted splits (canary a new model version) and an e2e gate proving it.
- **`pod_autoscaling`:** an e2e gate that drives a ManagedAgent's scale subresource from an HPA on a custom metric (e.g. calls per minute from M24's series).
- **`workload_sandboxing`:** a lane with gVisor installed, so sandbox isolation is shown with a real non-`runc` RuntimeClass.

## Running it

`make ai-conformance` runs the e2e gates cited above against the dev kind cluster (bootstrap it first with `hack/kind/bootstrap.sh`). The GKE rows are recorded runs, not part of the kind lane.
