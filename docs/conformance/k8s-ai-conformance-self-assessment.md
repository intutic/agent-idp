# Kubernetes AI Conformance — self-assessment

**Checklist:** CNCF Kubernetes AI Conformance, `docs/AIConformance-1.37.yaml` in [cncf/k8s-ai-conformance](https://github.com/cncf/k8s-ai-conformance) (the latest at the time of writing; re-checked 13 November 2026, unchanged since 20 October) · **Assessed:** Agent-IDP as of M56 (13 November 2026) · **Run:** `make ai-conformance`

## What this is, and what it is not

The CNCF program certifies a Kubernetes **platform** — infrastructure, Kubernetes, and the runtime add-ons together — and only one that already passes regular Kubernetes conformance. Agent-IDP is an operator and add-on stack that runs *on* such a platform, so **it cannot be certified by itself**, and this document does not claim that it is. What a platform vendor would need to know is:

1. which requirements Agent-IDP **satisfies itself** when it is installed (it brings the component the requirement asks for),
2. which it **exercises** (it depends on the requirement and proves the platform's implementation works for an agent workload), and
3. which it **leaves to the platform** (accelerator drivers, device plugins, node autoscaling).

Where this document cites evidence, the evidence is an e2e gate in `test/e2e/` that passes on the project's kind lane, or a recorded live GKE run. Requirements that need accelerators cannot be shown on kind; those rows say so rather than marking themselves N/A.

## Requirements

| Requirement | Level | Agent-IDP | Evidence |
|---|---|---|---|
| **networking / `ai_inference`** — Gateway API implementation for inference traffic (weighted splitting, header routing) | MUST | **Satisfies.** Installs agentgateway 1.6 (a Gateway API implementation, AAIF-hosted) as the one traffic plane for agent (A2A), tool (MCP) and self-hosted model traffic. A `ModelPool` with `routing.mode: InferencePool` gets an `HTTPRoute` on the shared Gateway. A canary pool (`routing.canaryOf`) splits that route by `weightPercent` across two InferencePools, and the canary also answers to the primary's model name. Header-based routing is the gateway's path and model-name matching: each pool has its own route path, and LiteLLM picks the pool by model name. | `M36:` (canary at 50%), `M15:`, `M21:`, `M22:` |
| networking / `advanced_inference_ingress` — Gateway API Inference Extension | SHOULD | **Satisfies.** Installs the Gateway API Inference Extension v1.6.2 CRDs and runs agentgateway with its inference extension. The operator renders an `InferencePool` (`inference.networking.k8s.io/v1`) per routed pool, plus llm-d's endpoint picker (llm-d-router v1.0.0), which picks the replica per request by queue depth, KV-cache use and prefix-cache hits. Failure mode is configurable (`FailOpen` by default). Measured on vLLM CPU replicas: calls spread across both replicas, and a call without the pool's key is refused. | `M36:` (nightly) |
| networking / `high_performance_networking` — multi-NIC pods | SHOULD | **Leaves to platform.** | — |
| networking / `disaggregated_inference` — prefill/decode split | SHOULD | **Leaves to platform.** ModelPool serves vLLM, SGLang or Ollama Standalone, or Ray Serve, none of them disaggregated. llm-d's prefill/decode split needs GPUs; it is a deferred row with that trigger. | — |
| **schedulingOrchestration / `gang_scheduling`** — an all-or-nothing gang scheduler runs | MUST | **Satisfies.** Installs Kueue and Volcano; ModelPool's RayService is gang-scheduled by Volcano, ModelBuild Workflows are admitted by Kueue. Validated on kind (structural) and on GKE. | `M12e:` gate; GKE lane (commit 86561f8) |
| **schedulingOrchestration / `cluster_autoscaling`** — autoscaler scales accelerator node groups for pending pods | MUST | **Leaves to platform**, and **exercises** it: a pending gang-scheduled GPU workload is exactly what drives a node-pool autoscaler. Shown on GKE with a T4 node pool (M12), not on kind. | M12 GKE T4 fine-tuning lane (commit 4281834) |
| **schedulingOrchestration / `pod_autoscaling`** — HPA works for accelerator pods, including custom metrics | MUST | **Satisfies for model serving, on resource and custom metrics.** A Standalone `ModelPool` whose `maxReplicas` lies above its floor gets a HorizontalPodAutoscaler on its serving Deployment (CPU utilization, `targetCPUUtilizationPercentage`), and the operator hands `spec.replicas` over to it; the kind lane installs metrics-server for this. With `autoscaling.metric: QueueDepth` it gets a KEDA ScaledObject instead, whose HPA scales on the engine's own queue (vLLM's waiting and running requests, from Prometheus) toward `targetQueueDepth`; the lanes install KEDA and Prometheus. Measured on vLLM CPU, both ways: load scales 1 → 2, the pool's reconciles leave the count alone, and the pool returns to 1 when the load stops. ManagedAgent's scale subresource reports no replicas: every agent runtime scales per session. | `M37:`, `M37b:` (nightly); envtests in `internal/controller/modelpool_controller_test.go` |
| **observability / `accelerator_metrics`** — per-accelerator utilization and memory | MUST | **Leaves to platform** (DCGM exporter or equivalent). | — |
| **observability / `ai_service_metrics`** — discover and collect workload metrics (Prometheus) | MUST | **Satisfies for its own services.** The operator serves Prometheus metrics (`:8443`); LiteLLM spans flow through an OpenTelemetry collector into per-agent usage metering (calls, tokens, cost), which also feeds anomaly detection (M24). | `M9:`, `M16:`, `M24:` gates |
| **security / `secure_accelerator_access`** — accelerator access mediated by device plugin/DRA | MUST | **Leaves to platform**, and **exercises** both paths. Agent-IDP never mounts devices: a ModelPool or ModelBuild asks for GPUs through the device plugin's resource (`nvidia.com/gpu`), or, with the operator's `gpuAllocation: dra`, through a ResourceClaim on NVIDIA's DRA driver (DeviceClass `gpu.nvidia.com`, the model by `productName`). Both shown on a GKE L4. | `M56:` (GKE L4 lane, 2026-11-12) |
| security / `workload_sandboxing` — strong isolation from the host kernel for untrusted (agent) code | SHOULD | **Satisfies.** A `SandboxClass` names the sandbox: agent-sandbox under a RuntimeClass (`gvisor` by default, or Kata, mapped to the cluster's own RuntimeClass name with `operator.env.runtimeClassNames`), or Agent Substrate actors (gVisor, or microVMs on nodes with `/dev/kvm`). Agents and `SandboxService` sandboxes get default-deny network policy and a guardrail sidecar on model egress; tenants with a hard isolation mode are denied `runc` and non-sandboxed classes at admission. The kind lane runs real gVisor: bootstrap installs `runsc` (release 20261123.2, checksum-pinned) on every node, and M5 checks that containerd started the sandbox pod with `runsc`. Shown beyond kind: Substrate microVMs (Kata on Cloud Hypervisor) on a GKE nested-virtualization node, GKE Sandbox, and Kata on OKD 4.22. | `M5:` (runtime handler `runsc`), `M5b:`, `M11:`, `M31:`, `M53:`, `M54:`; `M44:` on GKE Sandbox and M53's microVM class on GKE (2026-11-12); Kata on OKD (2026-11-13, [live-gke-lanes.md](../lanes/live-gke-lanes.md)); ManagedAgent webhook (runc denial) |
| **operator / `robust_controller`** — a complex AI operator with CRDs runs reliably: pods healthy, webhooks working, CRs reconcile | MUST | **Satisfies — this is Agent-IDP.** A controller-runtime operator with 26 CRDs (`platform.agentidp.io/v1beta1`), validating and defaulting webhooks, and reconcilers that converge under chaos (M11's operator-kill drill; M19's workflow survives an operator restart). | The full e2e suite; `M11:`, `M19:` gates |
| accelerators / `driver_runtime_management` | SHOULD | **Leaves to platform.** | — |
| accelerators / `gpu_sharing` | SHOULD | **Leaves to platform**, and **exercises** it. The platform sets up the sharing (GKE or the GPU Operator); a ModelPool asks for one share with `hardware.fractional: timeslice`, `mps` or `mig`, and is placed on nodes offering it. Two pools shared one L4 under time-slicing and under MPS. MIG selection is implemented but has not run on MIG hardware. | `M56:` (GKE L4 lane, 2026-11-12) |
| accelerators / `virtualized_accelerator` | SHOULD | **Leaves to platform.** | — |

## Summary

Of the checklist's nine MUST requirements:
- **Satisfies five itself:** `ai_inference`, `gang_scheduling`, `pod_autoscaling` (for model serving, on resource and custom metrics), `ai_service_metrics`, `robust_controller`.
- **Exercises two** the platform must provide: `cluster_autoscaling`, `secure_accelerator_access` (device plugin and DRA).
- **Leaves one** wholly to the platform's accelerator stack: `accelerator_metrics`.

Of the SHOULDs, it satisfies `advanced_inference_ingress` and `workload_sandboxing`, and exercises `gpu_sharing`.

A platform that installs Agent-IDP gains:
- the gang scheduler;
- the Gateway API traffic plane, with the Inference Extension;
- autoscaled model serving;
- sandboxed agents and code sandboxes (gVisor, Kata, or Agent Substrate microVMs);
- a conformance-grade AI operator.

It still needs its own accelerator drivers, device plugin or DRA driver, GPU sharing setup, accelerator metrics, and node autoscaler.

## Gaps worth closing before a platform vendor relies on this

The gaps listed in September and October (Gateway API model routing with weighted splits, an HPA gate, real gVisor, custom-metric autoscaling) are closed by M36, M37, the kind lane's `runsc` and M37b (KEDA on vLLM's queue depth, also run on an L4). What remains:
- **`disaggregated_inference`:** llm-d's prefill/decode split, which needs GPUs (recorded with its trigger in [docs/roadmap/deferred.md](../roadmap/deferred.md)).
- **`gpu_sharing` with MIG:** implemented, not yet run: MIG needs an A100- or H100-class GPU, and the project's GPU quota allows one L4.

## Running it

`make ai-conformance` runs the e2e gates cited above against the dev kind cluster (bootstrap it first with `hack/kind/bootstrap.sh`), nightly ones included: M36, M37 and M37b each compile a real vLLM model on CPU, so allow about three and a half hours. The GKE and OKD rows (M44, M56, the microVM class, Kata) are recorded runs, not part of the kind lane.
