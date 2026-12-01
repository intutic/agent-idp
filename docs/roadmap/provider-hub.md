# Provider hub: direction

Agent-IDP composes upstreams behind `ManagedAgent`. Until now each backend has been an enum value
and a switch case, and nothing has said which backends a cluster really has. Two things follow
from that: the API accepts values it does not enforce (`sandbox.runtime: kata`, a `fractional`
GPU), and the fleet cannot place an agent by what a cluster can run.

The direction, decided on 2026-11-11, is the one Kubernetes took for storage, networking and
runtimes: a small core, **Class objects** that name a provider, a `Ready` status that says the
provider exists on this cluster, and clusters that advertise their classes for placement.

This file records what each surveyed project is for this platform, the Class contract, and the
order of work. [deferred.md](deferred.md) holds the trigger rows. Part 1 (slices 0 to 10) was
decided on 2026-11-11 and finished on 2026-11-13; part 2 (slices 11 to 24) was decided on
2026-11-14 and adds serving and pipeline classes, five more upstreams, an out-of-tree provider
contract, and test lanes for what kind cannot run.

## The Class contract

A Class is a cluster-scoped object a platform admin writes, the way `MemoryClass` and
`HarnessClass` already are, and the way a StorageClass or GatewayClass is in Kubernetes.

- `spec.provider` names a provider, and is immutable. Providers are in-tree, except a
  `SandboxClass`'s `external` provider (part 2), which names a controller this repository does
  not contain.
- One block per provider carries its parameters; exactly the block matching `provider` is set.
- `status.conditions[Ready]` is true only when the provider's backend exists on this cluster.
  A class that is declared and not Ready is visible as such; it is never silently a no-op.
- An object that names a class is checked twice: at admission (the class exists and fits) and
  at reconcile (the class is Ready). Reconcile is the one that counts, because fleet spokes run
  without admission webhooks.
- A `FleetCluster` asserts the classes it offers, and a placement only chooses clusters that
  assert the class an agent names.

The first Class is `SandboxClass`, with two providers: `agent-sandbox` (a RuntimeClass) and
`substrate` (an Agent Substrate sandbox class in its own worker pool). Part 2 adds
`ServingClass` (for `ModelPool`) and `PipelineClass` (for `ModelBuild`); an object that names
no class behaves as it did before.

Out-of-tree providers follow Cluster API's precedent, which vm-api also uses: a versionless
reference to a provider-owned object (`apiGroup`, `kind`, `name`), a contract label on the
provider's CRD, and a small status contract the core reads without importing the provider.
Part 2 builds it for sandbox services (slice 19), with KubeVirt as its first provider (slice
20). Until 2026-11-14 it waited for someone else to write a provider; that wait was reversed
(Decisions).

## Survey, 2026-11-11

| Project | State upstream | Agent-IDP today | Decision |
|---|---|---|---|
| Agent Substrate 1.0.0 | CRDs `WorkerPool`, `SandboxConfig`, `CSIDriverConfig`; Atespace, ActorTemplate and Actor exist only on its gRPC API. Sandbox classes `gvisor` and `microvm` (which needs `/dev/kvm`). No device passthrough to actors. Plugins: a credential-provider gRPC service, object-store sidecars | The default runtime, through kagent. Each namespace's pool copies kagent's class | First-class sandbox provider: slices 1 to 3 |
| OpenRL v0.0.9 | A Tinker-compatible post-training API. No authentication, no Helm chart, internal CRDs. Cluster mode needs two GPUs and DRA; a single-process CPU mode exists | Nothing. `ModelBuild` and LoRA serving exist | RL provider: slice 5, after a spike |
| vm-api (was KubeVM) | No release and no controller image. One kind, `VirtualMachine`. Nothing creates a VM without vSphere; a KubeVirt provider is on its roadmap | Nothing | Deferred, with a trigger |
| Kueue v0.20 | `v1beta2` only. Cohorts are GA; DRA accounting and MultiKueue are beta | A ClusterQueue and LocalQueues per tenant; the queue label only on pipeline pods | Slice 6 |
| KubeRay v1.7.2 | RayJob, incremental RayService upgrades, token authentication | RayService only | Slice 6 |
| NVIDIA GPU Operator 26.7, NIM Operator 3.1, KAI Scheduler | The GPU Operator's `GPUCluster` mode allocates through DRA and cannot be combined with `ClusterPolicy` | A GPU count only. `hardware.accelerator`'s type and `hardware.fractional` are accepted and ignored | Slice 6 |
| Open Data Hub 3.6, OpenShift AI | One `DataScienceCluster`; each component `Managed` or `Removed` (Kueue may be `Unmanaged`); a handler registry and ordered provisioning | Bootstrap installs every upstream unconditionally | The pattern: slice 7. Coexisting: slice 8. Running on OpenShift: slice 9 |
| vCluster v0.37 | Apache-2.0. Shared-node tenancy is open source; sleep and automatic private nodes are commercial | Removed from `Tenant.spec.isolationMode` on 2026-09-22 | A fleet spoke only: slice 10 |

What is borrowed and from where:

- **Class, provider, Ready** from Kubernetes' own StorageClass, RuntimeClass and GatewayClass.
- **Managed, Unmanaged, Removed per upstream, with one status roll-up** from Open Data Hub.
- **Admission by suspending, and Cohorts for groups of tenants** from Kueue.
- **Isolation as tiers chosen by configuration** from vCluster: a namespace, a virtual control
  plane, a reserved cluster.

## Slices

Each slice has a live gate and waits for a go-ahead before the next.

| # | Milestone | Slice | Gate on kind |
|---|---|---|---|
| 0 | | This document, the trigger rows, the upstream watch | None: documents |
| 1 | M53 | `SandboxClass` with the `agent-sandbox` and `substrate` providers; `ManagedAgent.spec.sandbox.className`; one Substrate pool per class in use | Yes, for gVisor. A `microvm` class needs nodes with `/dev/kvm`, which kind on this hardware lacks |
| 2 | M23h | `FleetCluster.spec.sandboxClasses` and placement by class | Yes, the OCM fleet lane |
| 3 | M54 | `SandboxService` sandboxes as Substrate actors, after a spike | Yes |
| 4 | | Substrate's credential-provider and object-store plugins as install options. Deferred 2026-11-12 until a Helm-installable release (Decisions) | None until then; the cloud plugins need a cloud lane |
| 5 | M55 | OpenRL: the loop as a `ModelBuild` (method `openrl`) with the server beside it in the same pod, the adapter as a `ModelArtifact` ([rl-builds.md](../guides/rl-builds.md)) | CPU mode only |
| 6 | | GPU model matching, GPU sharing (`timeslice`, `mps`, `mig`) and DRA allocation; TPUs refused; KubeRay 1.7.2. Kueue on serving, cohorts and a RayJob runner declined (Decisions) | Unit and envtest; the GPU parts on the GKE GPU lane |
| 7 | | A read-only inventory of the upstreams (`kubectl get platforminventory cluster -o yaml`): API served, controller Available, version. Managed/Unmanaged declined (Decisions) | Yes |
| 8 | | Coexist with a `DataScienceCluster`: the inventory reports Open Data Hub; the platform creates and reads no ODH objects; with ODH's Kueue `Unmanaged` (Red Hat's Kueue operator) the platform's queues run on that Kueue ([openshift.md](../guides/openshift.md)) | No: ODH's non-OpenShift mode targets AWS, Azure and CoreWeave. Checked on OKD 4.22 with ODH 3.6 (2026-11-13) |
| 9 | | Run on OpenShift through the Helm chart: SCC-assigned IDs, a Route to the API, the API-server egress policy in `cidr` mode, OpenShift's DNS in every policy, webhooks, Kata through `runtimeClassNames`, and Agent Substrate with the `agent-substrate` SCC the operator grants per namespace ([openshift.md](../guides/openshift.md)) | No: checked on OKD 4.22 (OpenShift Local, and single-node OKD for Kata and Substrate) on GCE VMs (2026-11-13). gVisor does not run under CRI-O 1.35 |
| 10 | | vCluster as a fleet spoke. Spiked 2026-11-12: joins over OCM, runs gVisor, no Substrate (Decisions) | Yes |

## Part 2: survey, 2026-11-14

| Project | State upstream | Agent-IDP before part 2 | Part 2 |
|---|---|---|---|
| AIBrix v0.8.0 | Apache-2.0, every API `v1alpha1`. `ModelAdapter` (LoRA on vLLM), `PodAutoscaler` (HPA, KPA, APA), StormService, KVCache. Its controllers install alone (`config/standalone/*`). Its dependency bundle would replace this cluster's Gateway API CRDs (v1.6.3 with v1.2.1) and Ray CRDs (1.7.2 with 1.2.1). Its gateway needs Envoy Gateway, has no InferencePool support (#1233), and keys models by name across namespaces (#3121) | vLLM, SGLang and Ollama as Deployments or RayService; LoRA only on RayService | Slice 17: `ServingClass` provider `aibrix` for LoRA and autoscaling; its gateway is a trigger row |
| Kubeflow Pipelines 2.18.0 | Apache-2.0, no Helm chart. Bundles Argo Workflows v4.1.6 and would replace the shared `argoproj.io` CRDs with minimal ones; no Argo instance-ID support. Standalone has no authentication and runs every run in `kubeflow`. `POST /apis/v2beta1/runs` takes an inline pipeline spec. Its MLMD image is amd64-only until 3.0 | Argo Workflows cluster-wide; one `pipelinerunner.Runner` | Slice 18: an Argo instance ID, `PipelineClass` provider `kubeflow-pipelines` over REST |
| Harbor v0.26.0 | Apache-2.0, the Terminal-Bench team's agent-evaluation framework. Sandbox back-ends and agents plug in by import path; tasks name prebuilt images; a release about every three weeks | `SandboxService` serves one image, TrueForge's contract | Slices 15 and 16: a per-image sandbox API, a Harbor environment plug-in, eval runs, then evaluating a ManagedAgent |
| Kata Containers 4.3.1 | Apache-2.0. `kata-deploy` chart, default shim `qemu-runtime-rs`; on arm64 only the QEMU shims. Needs `/dev/kvm` | A RuntimeClass the API names; checked once by hand on OKD | Slice 13: a lane that runs it, Ready rules, the limits in the guide |
| Puter 26.11 | Server AGPL-3.0-only; `puter.js` Apache-2.0. Needs MariaDB, Valkey in cluster mode, a DynamoDB endpoint, S3 and wildcard DNS. No base-URL setting for its OpenAI and Anthropic providers; finds an Ollama on localhost; OIDC sign-in with a custom issuer | Nothing | Slice 21: run by the adopter beside the platform; its AI through the gateway; a tool server for its files |
| KubeVirt v1.9.1 | arm64 supported; since v1.9.0 runs VMs on kind without `/dev/kvm` by emulation | Nothing | Slice 20: the first provider outside the core |
| NIM Operator v3.1.3 | Operator Apache-2.0; NIM images proprietary and GPU-only | Nothing | Slice 24, with one GPU run on GKE |
| KAI Scheduler v0.19.0 | Apache-2.0, CNCF sandbox. A queue label and `schedulerName`; works without GPUs | Volcano gang-schedules Ray workers | Slice 22 |
| Kueue v0.20.6, MultiKueue | MultiKueue still beta; dispatches Jobs and Ray kinds, not Argo Workflows. OCM's `kueue-addon` wires hub and spokes | Kueue v0.20.1 | Slice 23, for one-container builds as Jobs |
| Agent Substrate 1.0.x | A snapshot location per ActorTemplate behind the `PerTemplateSnapshotLocation` preview gate (on in this install); device passthrough removed | One snapshot location for every agent | Slice 12 |
| kagent 1.0.1 | `workerPoolRef` is mutable: a change makes a new revision; live sessions stay on the old pool | `className` immutable | Slice 12, after a spike |
| gVisor under CRI-O | Documented since August 2026, best effort, needs CRI-O 1.37; releases from 20261026.0 reject every CRI-O pod (#16675) | A caveat in the OpenShift guide | Slice 13: a class reports it; working gVisor is a trigger row |
| MicroShift 4.22 (microshift-io) | A privileged container for x86_64 and aarch64 serving SCCs, Routes, openshift-dns and CRI-O | OpenShift checked by hand on OKD | Slice 14 |

## Part 2: slices

| # | Milestone | Slice | Gate |
|---|---|---|---|
| 11 | | This section, the trigger rows, the upstream watch | None: documents |
| 11b | | A finished run is never submitted again (a defect in the ModelArtifact, ModelBuild and AgentWorkflow reconcilers) | envtest; kind |
| 12 | M57 | A snapshot location per Substrate class; changing an agent's class within one provider | kind |
| 13 | M58 | A KVM lane VM; Kata; the microVM spec runs; gVisor under CRI-O reported by the class. Every Kata shim, QEMU ones included, runs in kind (`hack/kind/install-kata.sh`): M58 2/2 on the GCE KVM lane 2026-11-28 | Lane VM; GCE KVM lane |
| 14 | M59 | A MicroShift lane for the OpenShift API surface; the OKD lanes scripted (`hack/lanes/okd-crc.sh`, `hack/lanes/okd-sno.sh`). Single-node OKD scripted end to end 2026-11-29: M59 4/4, M58 2/2, M54 4/4, sandbox conformance on Kata and Substrate's gVisor (docs/lanes/openshift-lanes.md) | Lane VM; GCE OKD lanes |
| 15 | M60 | Harbor: a sandbox service on any class, a per-image sandbox API, the environment plug-in, eval runs | kind |
| 16 | M60b | Harbor evaluates a ManagedAgent by Replay (Decisions) | kind |
| 16b | M60b | Harbor evaluates a ManagedAgent by Bridge: a clone per trial with the trial's environment as an MCP tool. Done 2026-11-15 | kind |
| 17 | M61 | `ServingClass`; AIBrix (adapters through its runtime sidecar, PodAutoscaler); a pool's adapters and an agent's `loraAdapters` no longer ignored. Done 2026-11-15: envtest; M61 4/4 on kind with real vLLM | envtest; kind, nightly |
| 18 | M62 | Argo instance ID (Argo v4.1.6); `PipelineClass`; Kubeflow Pipelines 2.18.0 over REST, its executors on the tenant's Kueue queue. Done 2026-11-15: envtest; M62 2/2 on kind | kind |
| 19 | M63 | The out-of-tree sandbox provider contract (`external` classes, Native services; docs/spec/sandbox-provider-contract.md), the provider inventory (`PlatformInventory.status.providers`), the conformance suite (`make sandbox-conformance`). Done 2026-11-16: envtest; conformance on kind, `gvisor` and `substrate-gvisor` pass every check (docs/conformance/sandbox) | kind |
| 20 | M64 | KubeVirt, outside the core (providers/kubevirt). On arm64 without KVM the provider swaps KubeVirt's host-passthrough CPU for QEMU's max at define time (a hook sidecar): M64 passed on arm64 kind by emulation 2026-11-29. Done 2026-11-16: envtest on KubeVirt's real VMI CRD; M64 on the GCE KVM lane, every conformance check | GCE KVM lane; x86_64 kind by emulation |
| 21 | M65 | Puter beside the platform (hack/puter): upstream's image, its AI on the platform's models through a model-client External agent and puter-model-adapter, sign-in through a Dex client (`dex.extraClients`), a user's files for agents through puter-mcp on a folder-scoped Puter token. Done 2026-11-16: envtest; M65 2/2 on kind | kind, nightly |
| 22 | M66 | KAI Scheduler in place of Volcano (`kai.enabled`, `WITH_KAI=1`): Ray pools gang-schedule and Standalone pools schedule through KAI, each tenant's in its own Queue with GPUs held to `maxGPUs`; a pool says why it cannot be placed (`Unschedulable`, under any scheduler). Done 2026-11-16: envtest; M66 2/2 on kind on KAI, M12e on Volcano. KAI's GPU sharing (`hardware.fractional: kai`) added 2026-11-28, M66b passed 2026-11-28 on the GKE L4 lane (`GPU_MODE=kai`). Memory caps (`kai.gpuSharingMode: HamiCore`, HAMi's isolator) and NIM pools on a share added 2026-11-28; M66b 2/2 and M67 2/2 under HamiCore passed 2026-11-29 on one L4 | kind; GKE GPU lane |
| 23 | M23j | MultiKueue on the OCM fleet: a `kueue-job` PipelineClass runs a build as one Job that Kueue admits, and with `multiKueue` through each tenant's MultiKueue queue on a fleet worker; the operator makes the tenants' queues on the hub and, by ManifestWork, on the workers; Kueue v0.20.6. Done 2026-11-17: envtest; M23j 2/2 on the OCM fleet lane. Added 2026-11-28: openrl builds on a pipeline with `rlServer` (server, loop and export in one pod), and the Karmada fleet (worker queues as Karmada templates); M23j 3/3 on both fleets | OCM and Karmada fleet lanes |
| 24 | M67 | NVIDIA NIM: a `nim` ServingClass runs a pool's NIM image (an `oci` ModelArtifact of format `image`, its manifest verified by onboarding) as a NIM Operator NIMService pinned to that digest, on the pool's GPUs; the GPU run on the GKE serving lane (`WITH_NIM=1`) | envtest; GKE GPU lane: M67 passed 2026-11-28 (Llama 3.1 8B NIM on one L4), and 2026-11-29 with the NIM on a 0.85 KAI share beside a vLLM pool |

## Decisions

### Class objects as the provider contract — 2026-11-11

- Decision: providers are named by cluster-scoped Class objects with in-tree providers and a
  Ready status. No out-of-tree provider contract yet.
- Rationale: two Classes already exist in this API; a Class makes a declared backend an
  enforced one; an out-of-tree contract has no second party to serve.

### Agent Substrate first — 2026-11-11

- Decision: the first provider work makes Agent Substrate selectable per agent and per sandbox
  service.
- Rationale: it already runs on every lane, reached 1.0 on 2026-11-05, and its sandboxes are
  what an RL rollout and a code-execution service both need.

### vm-api deferred — 2026-11-11

- Decision: no virtualization provider until vm-api ships a release with a provider that
  creates a VM on kind.
- Rationale: there is nothing to run, and its API group has already changed once
  (`kube-vm.io` to `vm-api.io`).

### vCluster and OpenShift reopened — 2026-11-11

- Decision: vCluster returns as a kind of fleet spoke, never as a tenant isolation mode.
  Coexisting with Open Data Hub and running on OpenShift become slices.
- Rationale: a virtual control plane registered as a spoke reuses fleet placement as it is;
  the 2026-09-22 decision that a reserved cluster is the strong isolation mode stands.

### vCluster spokes offer agent-sandbox classes, not Substrate ones — 2026-11-12

- Finding: an OSS vCluster (v0.37.7, shared nodes) joins the hub through OCM like any spoke
  (`clusteradm join` from its kubeconfig, then accept), and with `sync.fromHost.runtimeClasses`
  its pods run under the host's gVisor. Substrate cannot run in one: its node agent owns
  `/var/lib/ate`, `/dev` and the kubelet's device-plugin directory on each node, which the host's
  Substrate already holds.
- Decision: a vCluster spoke's FleetCluster asserts only agent-sandbox classes, and placement by
  class (slice 2) keeps Substrate agents off it. A fleet lane that builds vCluster spokes and a
  placement spec are the next step; Open Data Hub (slice 8) and OpenShift (slice 9) need a cluster
  this machine cannot run: ODH's non-OpenShift mode targets AWS, Azure and CoreWeave.

### An inventory of upstreams, not an installer — 2026-11-12

- Decision: slice 7 is a cluster-scoped `PlatformInventory` named `cluster`, status only: for each
  upstream the platform integrates with (cert-manager, kagent, Agent Substrate, agent-sandbox,
  agentgateway, Volcano, KubeRay, Argo Workflows and Events, Kyverno, Kueue, External Secrets,
  OCM), whether its API is served, whether its controller is Available, and its version. Open Data
  Hub's Managed, Unmanaged and Removed states are not adopted.
- Rationale: those states mean the operator installs and removes components; here it never has,
  and D7 keeps every upstream a prerequisite that bootstrap installs, so a cluster's owner
  upgrades each on its own schedule. What a hub needs from them is to know what the cluster runs.
  Slice 8 found no need for an "Unmanaged" switch: with Open Data Hub's Kueue `Unmanaged`, the
  platform's queues run on Red Hat's Kueue unchanged (checked on OKD 4.22, 2026-11-13).

### No Kueue on serving, no cohorts, no RayJob runner yet — 2026-11-12

- Decision: slice 6 ends with the hardware refusals and KubeRay 1.7.2. Model pools and sandboxes
  get no Kueue queue label; tenants get no cohorts; builds get no RayJob runner.
- Rationale: a tenant's `maxGPUs` already bounds serving through the Workspace's ResourceQuota on
  `requests.nvidia.com/gpu`, and Kueue on a RayService fights its scale-to-zero (charts/agent-idp
  README); sandboxes use no GPUs. Cohorts need a tenant group, which the API does not have. No
  build method needs a Ray cluster: Unsloth and OpenRL run as Argo steps. Each returns when its
  consumer does: a tenant group, a Ray-native build method.

### Hardware the platform cannot honour is refused — 2026-11-12

- Decision: `hardware.fractional` other than `none` and `tpu-*` accelerators are refused by the
  API. Superseded the same day for `fractional` and the GPU model (next entry); TPUs stay refused.
- Rationale: nothing read `fractional`; a TPU pool served on CPU on the standalone engines and
  asked Ray for NVIDIA GPUs. A value the API accepts and ignores is a defect here.

### The GPU model and GPU sharing are enforced; DRA is an operator setting — 2026-11-12

- Decision: `hardware.accelerator` selects the GPU model through a node affinity with two terms,
  either of which matches: GKE's `cloud.google.com/gke-accelerator` and GPU Feature Discovery's
  `nvidia.com/gpu.product`. `hardware.fractional` is allowed again for one share (count 1) of a
  `gpu-*` accelerator: `timeslice` and `mps` select nodes by GKE's
  `cloud.google.com/gke-gpu-sharing-strategy` or GFD's `nvidia.com/gpu.sharing-strategy` (an MPS
  pod gets `hostIPC`), and `mig` selects a partitioned node (GKE's partition-size label, or GFD's
  single MIG strategy). The cluster sets up the sharing; the API selects it. With the operator
  setting `operator.env.gpuAllocation: dra`, a Standalone pool's GPUs become a ResourceClaim of
  NVIDIA's DRA driver (DeviceClass `gpu.nvidia.com`, the model by `productName`); a shared GPU or a
  Ray pool under DRA reports `UnsupportedHardware`. `ManagedAgent.spec.model.hardware` is no longer
  required: the pool's hardware serves the agent, and admission warns when the two differ.
- Rationale: two label families cover GKE and every cluster running the GPU Operator without a
  chart setting. GKE's DRA support shares no GPU, and a Ray worker's GPU count comes from the
  device plugin's resource. A MIG slice's GFD product name carries its profile, which a node
  selector cannot match by prefix, so on GFD nodes `mig` takes any slice of the single strategy.

### OpenRL runs beside each RL loop, not as a shared service — 2026-11-12

- Decision: an openrl ModelBuild runs its own OpenRL server as a native sidecar of the loop's pod,
  bound to loopback, in CPU single-process mode from an image built from upstream at a pinned tag.
- Rationale: OpenRL has no authentication, and its save and load calls take any path, so a server
  is one trust domain. Pipelines of every tenant share a namespace, where a NetworkPolicy cannot
  scope a server to one workflow; the pod's loopback can. Upstream publishes only a CUDA image,
  and its cluster mode needs two GPUs and DRA.

### Substrate's cloud plugins wait for a Helm-installable release — 2026-11-12

- Decision: slice 4 adds no install option. The GCP Secret Manager credential provider and the
  Azure Blob object store become options when one ships a release that installs through
  Substrate's Helm chart; a row in deferred.md and the weekly upstream watch track it.
- Rationale: neither has a release, both install only through Substrate's own `ate-setup` or
  kustomize path rather than the chart `kagent install` uses, and each needs a cloud account
  to gate. Options nobody can install or test here would be untested code.

### Sandbox servers reach Substrate's router through an operator relay — 2026-11-12

- Decision: on a `substrate` class, a SandboxService's server calls Substrate's API with its own
  service-account token, granted `editor` on its namespace's atespace by the operator, and reaches
  its actors through a relay in the operator's manager. Only the operator's identity is added to
  Substrate's bootstrap owners and the router's allowlist.
- Rationale: the router admits only the SPIFFE IDs its install lists, and each server, in its own
  namespace, has its own; an access policy can be granted at run time, an install value cannot.
  The relay admits a server only to its own namespace's atespace.
- Amended the same day: the relay runs in its own Deployment (`agentidp-substrate-relay`, the
  manager binary with `--substrate-relay-only` under the operator's service account, so the same
  identity), so an operator restart no longer cuts a running command and sandbox traffic no
  longer shares the operator's process. It sends at most 20 TokenReviews a second for tokens it
  has not seen. The operator also sweeps the atespaces of deleted namespaces, which kagent never
  deletes.

### OpenShift through the Helm chart, not an OLM bundle — 2026-11-12

- Decision: on a cluster serving `security.openshift.io/v1`, the operator leaves the user, group
  and fsGroup of the pods it renders (sandbox servers, sandboxes, a pool's model sync) to the
  SecurityContextConstraints, and the chart leaves out MinIO's fsGroup and Dex's user; the chart
  adds a passthrough Route to the API when `apiServer.route.enabled`. No OLM bundle.
- Rationale: OpenShift's restricted SCC assigns those IDs from the namespace's range and refuses
  any other, and everything else in the chart already runs non-root without privileges. An OLM
  bundle would package the operator alone, while the platform needs kagent, Substrate,
  agentgateway, Argo and the rest installed first; OpenShift installs Helm charts natively, so the
  chart stays the one install path. A bundle returns when the prerequisites can be OLM
  dependencies.

### Part 2: out-of-tree providers are built now — 2026-11-14

- Decision: supersedes "No out-of-tree provider contract yet" (2026-11-11) and the first row of
  part 1's "Not building". A `SandboxClass` provider `external` names a controller and a
  provider-owned template; a provider inventory goes into `PlatformInventory`; a conformance
  suite runs against any sandbox class. KubeVirt VM sandboxes are the first provider, in their
  own Go module that the core does not import.
- Rationale: the user chose to build it ahead of a second party. A provider that lives outside
  the core from its first day is what proves the contract; one written inside it would not.

### Part 2: a VM provider without vm-api — 2026-11-14

- Decision: supersedes "no virtualization provider until vm-api ships" (2026-11-11) for VMs as
  sandboxes: KubeVirt is reached directly through the external contract. The vm-api row stays
  in deferred.md; a vm-api provider would be a sibling of the KubeVirt one.
- Rationale: KubeVirt v1.9 runs on kind by emulation and on KVM in the lane VM; vm-api still has
  no release, image or provider (checked 2026-11-14).

### Part 2: serving and pipeline providers are Classes — 2026-11-14

- Decision: `ServingClass` (providers `aibrix`, then `nim`) on `ModelPool.spec.serving.className`,
  and `PipelineClass` (providers `argo-workflows`, `kubeflow-pipelines`, then `kueue-job`) on
  `ModelBuild.spec.pipelineClassName`. Unset keeps today's behaviour.
- Rationale: the Class contract already covers "which backend, and does it exist here"; a
  second mechanism for serving and pipelines would be two ways to say one thing.

### Part 2: AIBrix's controllers, not its gateway — 2026-11-14

- Decision: AIBrix supplies LoRA loading and autoscaling on the platform's own vLLM pools.
  Routing stays on agentgateway with llm-d's endpoint picker. Its dependency bundle is never
  installed.
- Rationale: its gateway needs Envoy Gateway and a gateway hard-coded in `aibrix-system`, has no
  InferencePool support, and groups models by name across namespaces, which crosses tenants. Its
  bundle would replace this cluster's Gateway API and Ray CRDs with older versions.

### Part 2: Kubeflow Pipelines beside the platform's Argo — 2026-11-14

- Decision: the platform's Argo controller gets an instance ID, so it runs only its own
  Workflows; Kubeflow Pipelines keeps its own controller and is called over its REST API. Its
  `argoproj.io` CRDs are filtered out of its install.
- Rationale: KFP bundles its own Argo and minimal CRDs and has no instance-ID support; without
  one, the platform's cluster-wide controller would also run KFP's (and Data Science Pipelines')
  Workflows. KFP's Go client would move this module to Go 1.27 and client-go 0.37.

### Part 2: Harbor and Puter are clients; Puter is never shipped — 2026-11-14

- Decision: Harbor's trials run in platform sandboxes through a plug-in kept in this repository
  (`sdk/python/agentidp-harbor`); no Harbor code is vendored. Puter is run by the adopter from
  upstream's image; this repository holds an example install, a model adapter and a tool server,
  and never builds, publishes or vendors Puter.
- Rationale: Harbor's plug-in points are import paths, so no fork is needed. Puter's server is
  AGPL-3.0-only, outside the CNCF licence allowlist.

### Part 2: what the held-back items became — 2026-11-14

- Decision: supersedes part 1's "Not building" list (below).
  - KubeVirt: slice 20. NIM: slice 24, with one GPU run. KAI Scheduler: slice 22. MultiKueue:
    slice 23, for one-container builds; Argo builds cannot be dispatched upstream.
  - A snapshot location per class: slice 12, through Substrate's per-template location (one
    storage back-end per install remains Substrate's limit).
  - Changing an agent's class: slice 12, within one provider and for agents that are not
    placed, if a spike shows kagent moves new sessions and leaves live ones.
- Rationale: the user asked for every held-back item to be addressed. Upstream changed for four
  of them since 2026-11-11 (KubeVirt's emulation fix, Substrate's per-template location,
  kagent's mutable pool reference, KAI joining the CNCF).

### Part 2: Harbor evaluates a ManagedAgent, Replay first — 2026-11-15

- Decision: Replay ships in slice 16; Bridge follows as slice 16b.
  - Replay runs the agent's CLI as a Harbor installed agent in each trial's sandbox, on a key
    minted for the run: an External ManagedAgent with the agent's model and the run's budget,
    deleted at the end. `ModelAccessStatus` gains `model`, the router model the key allows.
  - Native services gain `native.gateway`: on Cilium, `egressCIDRs` cannot open the gateway,
    because CIDR rules there match external addresses only.
  - The plug-in runs commands under `bash`, creates Harbor's artifacts directory, sends the
    server's maximum exec timeout when Harbor sends none (the 60-second default killed installs),
    and follows symlinks when uploading a directory (tasks mounted from a ConfigMap).
- Rationale (spike on kind, 2026-11-15):
  - Replay: Claude Code installed and answered through the gateway on the run's key, in about
    80 seconds a trial with mockllm.
  - Bridge: a framework agent bound to an MCP Service answered from its tool 64 seconds after
    creation (M31's AutoGen spec), so a clone per trial is affordable. It needs its own pieces:
    an MCP server in the runner backed by Harbor's environment calls, the clone lifecycle, and
    an A2A client. They make a slice of their own.

### Part 2: nothing from slices 13 to 16 left narrowed — 2026-11-15

- Decision: the user asked that nothing be deferred. What slices 13 to 16 had narrowed is built:
  - **Native services on Substrate classes.** The server makes an ActorTemplate per image a caller
    names, from the inputs the operator gives it; images by digest (the plug-in pins a task's
    tag through the registry API); NonRoot by the exec daemon dropping to the sandbox user inside
    the actor; Internet and gateway egress as Substrate hostname rules; each sandbox's TTL in its
    actor's name; the relay carries `GET /files`.
  - **Results in the object store:** the runner uploads each job and its summary to S3 or MinIO.
  - **Terminus-2 nightly,** with mockllm taught Terminus's JSON reply.
  - **Every Replay CLI** has a spec (nightly); **Bridge** is built (slice 16b).
  - **The microVM spec** runs on a GCE VM with nested virtualisation (`hack/lanes/gce-kvm.sh`),
    the Lima VM being too small for the whole platform; **the OKD lane** runs from its script.
  - **harbor-runner** is in the licence scan.
- Rationale: Substrate's limits are real (digests only; user by capabilities; egress by
  hostname); each is met inside its model rather than refused.

### Part 2: AIBrix's standalone controllers, as shipped, do not run — 2026-11-15

- Decision: `hack/kind/install-aibrix.sh` runs AIBrix v0.8.0's ModelAdapter controller with
  `--enable-runtime-sidecar` and `--disable-webhook`, and installs no AIBrix webhook.
- Rationale: as published, the adapter bundle's `aibrix-lora-` name prefix renames the cert Secret,
  Service and webhook configurations its cert rotator hard-codes, and with webhooks on the
  controller registers one per AIBrix kind and fails on KVCache, whose type it never registered.
  The operator writes complete ModelAdapters, so their defaulting webhook adds nothing, and the
  sidecar is the only path for `s3://` adapters (AIBrix's direct path takes only `huggingface://`).
  Worth an upstream issue; drafted only on the user's word.

### Part 2: the Sandbox Provider Contract's shape — 2026-11-15

- Decision: contract v1alpha1 (docs/spec/sandbox-provider-contract.md). A class names a
  cluster-scoped template by `{apiGroup, kind, name}`; the sandbox kind is the template kind
  without `Template`; both CRDs carry the label `sandbox.agentidp.io/v1alpha1` (versions joined by
  `_`) and the sandbox CRD names its controller in `sandbox.agentidp.io/controller`. A sandbox is
  the template's `spec.template.spec` plus `spec.sandbox` (token Secret, exec image, image, env,
  user, resources, pod labels); the provider reports `status.ready`, `status.address` or
  `status.failureMessage`. The server, not the provider, times sandboxes out.
- Rationale: Cluster API's shape, which vm-api also uses, so a vm-api provider is a sibling. The
  operator reads the template into the server's settings, so the server needs a Role on the
  sandbox kind alone. The service's NetworkPolicies select the pod labels the provider applies, so
  egress and daemon access stay the platform's. Native services only: TrueForge's claims and Code
  Mode's NATS relay are agent-sandbox mechanisms.

### Part 2: the provider ClusterRole is aggregated, not generated — 2026-11-15

- Decision: providers ship a ClusterRole labelled `sandbox.agentidp.io/aggregate-to-operator`; the
  chart's `agentidp-sandbox-providers` aggregates them and is bound to the operator, beside the
  generated manager role.
- Rationale: the operator grants each server a Role on a kind it cannot know at build time, and
  may grant only what it holds. Aggregation adds a provider without a chart change; a marker could
  not name the kind.

### Part 2: sandbox conformance shells out to kubectl — 2026-11-15

- Decision: `cmd/sandbox-conformance` reaches the services through `kubectl port-forward`.
- Rationale: client-go's port-forward pulls `moby/spdystream` and `gorilla/websocket` into the
  module; the e2e suite already drives kubectl.

### Part 2: how Puter runs beside the platform — 2026-11-16

- Decision: Puter is an External ManagedAgent with no `url`, a client of the platform's models
  only; its budgeted key sits in an adapter that Puter's Ollama provider calls, reachable from
  Puter's pods alone. Puter runs as one replica on SQLite and its local object store, behind a
  Gateway of its own, and signs users in through a Dex client (`dex.extraClients`). Agents reach a
  user's files through puter-mcp in their own namespace, on a Puter token that Puter limits to one
  folder (`fs:<folder uid>:write`), which puter-mcp limits again.
- Rationale: a key belongs to one agent, and a model client needs no gateway route, card or A2A
  endpoint. The platform's Gateway runs every request body through the agents' guardrail hook,
  buffered, which Puter's uploads and live connections must not go through. The full stack
  (MariaDB, Valkey, DynamoDB, a bucket) is what a second replica needs and the guide names it. A
  ToolBinding names a Service in the agent's own namespace, and a token per namespace keeps one
  team's agents out of another's folder. With signup off (the default), Dex users need an account
  first; `PUTER_ALLOW_SIGNUP=1` lets them make one, and opens Puter's own signup too.

### Part 2: KAI Scheduler for serving pods, a queue per tenant — 2026-11-16

- Decision: `kai.enabled` (exclusive with `volcano.enabled`) puts every pool's pods on KAI
  Scheduler v0.19: Ray pools by KubeRay's batch scheduler and the RayService's queue label, and
  Standalone pools (prefill replicas too) by scheduler name and label. Each Tenant gets a KAI Queue
  `tenant-<name>` under `kai.parentQueue`, with GPU quota and limit `maxGPUs` and CPU and memory
  unbounded; pools outside a tenant use `kai.queueName`. A pool whose pods cannot be placed reports
  `Unschedulable` with the scheduler's message, under any scheduler.
- Rationale: KubeRay 1.7.2 takes one batch scheduler per install (its scheduler manager), so the
  two are exclusive, and M12e's Volcano spec and M66 each skip under the other. Checked on kind:
  KAI treats a Deployment's pods as non-preemptible, which schedule only within quota, so the
  platform's queues need quota, not only a limit; a pod without a queue label lands in KAI's
  default-queue (quota 0) and never schedules; KAI's pod webhooks match only its own pods. A
  queue per tenant reuses `maxGPUs` as Kueue already does for builds, so one number caps a
  tenant's GPUs for training and serving. KAI's fractional GPUs are left to the GKE GPU lane
  (slice 24): `hardware.fractional` stays the device plugin's. (Superseded 2026-11-28, below.)

### Part 2: KAI's GPU sharing is `hardware.fractional: kai` — 2026-11-28

- Decision: `fractional: kai` with `gpuFraction` (0.001 to 0.999; CEL ties the two) gives a
  Standalone pool's pods KAI's `gpu-fraction` annotation and no `nvidia.com/gpu`; the engine is
  held to its share (vLLM's `--gpu-memory-utilization`, SGLang's `--mem-fraction-static` scaled).
  Refused with a reason: off KAI (`UnsupportedHardware`), on a RayService (admission and
  reconcile), on a NIM, and under DRA allocation. One share of one GPU, like the other modes.
- Rationale: it shares GPUs without node-pool setup, which the device plugin's modes need. Ray
  derives a worker's GPUs from its `nvidia.com/gpu` limit, and a NIM sizes itself to the whole GPU
  it sees, so neither keeps to a share. KAI v0.19's default mode isolates no memory, so each
  engine's own memory flag does. KAI points a shared pod at its GPU through NVIDIA's container
  toolkit, which GKE's device plugin lacks: the GKE lane's `GPU_MODE=kai` follows NVIDIA's GKE
  recipe (GPU Operator v26.7.3, its driver off, CDI default). KAI v0.19 hands a share its GPU
  through `NVIDIA_VISIBLE_DEVICES` even then, so its shared pods take the Operator's `nvidia`
  RuntimeClass (KAI's default; without it the pod saw no GPU). Gate: M66b on one L4.

### Part 2: MultiKueue builds as Jobs, the wiring by script — 2026-11-17

- Decision: a third pipeline provider, `kueue-job`, runs a build as one suspended `batch/v1` Job in
  its tenant's queue; with `multiKueue`, in the tenant's MultiKueue queue `tenant-<name>-mk` (the
  tenant's quota and the manager's admission check), which Kueue dispatches to a fleet worker. The
  operator makes each tenant's MultiKueue queues on the hub and, through an OCM ManifestWork, the
  namespace and LocalQueue on every worker the MultiKueueConfig names. The MultiKueue objects, the
  workers' Kueue and ServiceAccounts and the object store's reach are the lane's
  (`hack/fleet/setup-multikueue.sh`).
- Rationale: MultiKueue dispatches Jobs, not Argo Workflows, so only one-container builds go across
  the fleet; openrl's two steps are refused by name. A second queue per tenant keeps the admission
  check off the tenant's Argo builds, which share its first queue. Kueue matches a dispatched
  workload's namespace and LocalQueue by name on the worker, so the operator, which knows the
  tenants, puts them there. OCM's kueue-addon would make the MultiKueue objects, but its release
  speaks Kueue's v1beta1 API, which v0.20 no longer serves (a trigger row). Kueue moved to v0.20.6.

### Part 2: NIM through a ModelArtifact, pinned to its digest — 2026-11-17

- Decision: a NIM is named by a ModelArtifact like any model: source type `oci` (reserved until
  now), format `image`, onboarded by reading its registry manifest (with the optional
  `workflowTemplates.ociCredentialsSecret` for nvcr.io) and pinned to that manifest's digest, which
  the pool's NIMService runs (`<tag>@sha256:<digest>`). The `nim` ServingClass carries the names of
  the NGC Secrets in each pool's namespace; the operator never reads the key. A NIM is its own
  engine on its own GPUs, so the engine's knobs are refused at admission and reconcile, and
  `baseModel` must be the NIM's served name, which the router sends.
- Rationale: verified, licence-gated artifacts are how every pool is fed (`artifactRef` is
  required and a pool waits for Verified and LicenseApproved); a NIM that bypassed them would be
  the one model nobody verified. A tag can move; the digest onboarding saw cannot. The NIM
  Operator's HPA on CPU stands in for the pool's own, so a pool's autoscaling keeps its meaning.

### Part 2: an openrl build runs as one pod on a kueue-job class — 2026-11-28

- Decision: supersedes "openrl's two steps are refused by name" (2026-11-17). A `kueue-job`
  pipeline with `rlServer` runs an `openrl` build as the one pod of its Job: the OpenRL server as
  a native sidecar on 127.0.0.1, the build's loop as an init container, then the pipeline's own
  container, which publishes the adapter (`images/model-onboard/export_adapter.py`, which Argo's
  `aidp-rl-openrl` now runs too). The three share an emptyDir; the pod gets no service-account
  token. Only an `openrl` build runs on such a pipeline, and an `openrl` build needs one.
- Rationale: MultiKueue dispatches a Job, so a build that crosses the fleet must be one Job. Argo
  ran the server as a sidecar of the loop's step already; the export step reads only what the
  loop saved, so it can follow the loop in the same pod. Gate: M55 3/3 on kind, M23j's openrl
  spec on both fleets.

### Part 2: MultiKueue on the Karmada fleet — 2026-11-28

- Decision: supersedes "Karmada lanes: not supported" (slice 23). On a hub whose fleet backend is
  Karmada, the operator stores each tenant's worker namespace and LocalQueue as templates on the
  Karmada control plane with a PropagationPolicy naming exactly the Karmada members the
  MultiKueueConfig lists. With none left, or the tenant deleted, it deletes the templates before
  the policy (Karmada keeps what a deleted policy alone propagated). Its role there
  (`config/karmada/operator-rbac.yaml`) allows LocalQueues; the lane serves Kueue's LocalQueue CRD
  on karmada-apiserver without the conversion webhook, which lives on the hub. A worker counts as
  an OCM one only when its ManagedCluster exists.
- Rationale: the operator already reaches Karmada for fleet placement; Kueue matches a dispatched
  workload's namespace and LocalQueue by name on the worker, which is all Karmada has to carry.
  The ManagedCluster check came from the lane: a stale OCM namespace left by an earlier fleet made
  a Karmada worker look like an OCM one. Gate: M23j 3/3 on the Karmada fleet lane.

### Part 2: KAI memory caps through HAMi, and NIM pools on a share — 2026-11-28

- Decision: amends "KAI's GPU sharing is `hardware.fractional: kai`" (above). The operator's
  `kai.gpuSharingMode` follows KAI's `global.gpuSharingMode`. With `HamiCore` (KAI v0.19 plus
  HAMi's kai-resource-isolator, chart 1.1.0-chart) each shared container sees and may allocate
  only its share of the GPU's memory, so the engines take their whole visible GPU (no
  `--gpu-memory-utilization`, no scaled `--mem-fraction-static`; vLLM's batch scales with the
  share, 2026-11-29), and a NIM pool may take a share,
  which it was refused before. Under `NonMemoryEnforced` (KAI's default) the engines keep holding
  themselves to their share and NIM shares stay refused. The GKE lane's `GPU_MODE=kai` installs
  HamiCore and the isolator by default, on g2-standard-8.
- Rationale: KAI's default isolates nothing, so a NIM, which sizes itself to the GPU it sees,
  could not keep to a share. HAMi's library caps what CUDA reports and allocates per container,
  from the node's GPU memory label times the fraction. On GKE's COS nodes the isolator's one
  working path setting is `paths.containerVgpuMount` (`/home/kubernetes/bin/nvidia/vgpu`). Gate:
  M66b's HamiCore check and M67's share spec on one L4.

### Part 2: KubeVirt on arm64 kind by emulation; every Kata shim in kind — 2026-11-28

- Decision: supersedes the limits that KubeVirt guests do not boot on arm64 kind and that only
  Kata's Cloud Hypervisor runs in kind. The KubeVirt provider, with `EMULATED_CPU` set (the kind
  installer sets it on arm64 hosts without KVM), adds a KubeVirt hook sidecar to each VM that
  rewrites the domain's `host-passthrough` CPU to QEMU's `max` (KubeVirt's `Sidecar` feature gate).
  `hack/kind/install-kata.sh` makes a kind node fit for every kata-deploy shim: the host's
  vhost_vsock and vhost_net loaded before the cluster starts, each node's /dev/shm enlarged, and
  D-Bus running in each node.
- Rationale: KubeVirt admits only host-passthrough on arm64, which libvirt cannot give without
  KVM; at define time the hook is the one place it can change. A kind node is a container: it
  copies the host's /dev at start, Docker gives it 64 MiB of /dev/shm (QEMU backs guest memory
  there with virtio-fs, and the guest's agent never answers past it, kata-containers#5692), and it
  runs no system bus (runtime-rs puts the VM's cgroup in systemd over it). Gates: M64 on arm64
  kind (Docker Desktop, 13/13 conformance checks); M58 2/2 and kata-qemu-runtime-rs conformance
  14/14 on the GCE KVM lane. Kata still needs `/dev/kvm`.

## Part 3: what part 2 left out, reviewed — 2026-11-30

The user asked which "Not building" rows could be built, then to build them.

| # | Milestone | Slice | Gate |
|---|---|---|---|
| 25 | | Per-sandbox images on Substrate: already built on 2026-11-15 (Native services make an ActorTemplate per image); the stale rows corrected | Documents |
| 26 | M60c | Evaluations from a `PipelineBinding`: `spec.eval` and the `EvalRun` kind, started by hand, per event or on an agent's change. Done 2026-11-30: envtest; M60c 3/3 on the GCE kind lab, M60 and M19b beside it | envtest; kind |
| 27 | M58 | Kata on Firecracker: `KATA_FC=1 hack/kind/install-kata.sh` (a devmapper thin-pool per node; containerd's own release, which has the snapshotter kind's lacks). Done 2026-11-30: M58 2/2 under `kata-fc`, conformance 14/14 (docs/conformance/sandbox/kata-fc.yaml) | GCE KVM lane |
| 28 | M60d | Harbor compose tasks and image builds in Docker sandboxes: `native.docker` (privileged in its VM, only as root under a Kata RuntimeClass; the chart's Kyverno policy admits it only under `kyverno.vmRuntimeClasses`), and the plug-in's compose mode on Harbor's `DinDComposeOps`. Done 2026-11-30: M60d 2/2 on the GCE KVM lane (`kata-qemu-runtime-rs`), M60 and M60c beside it | GCE KVM lane |
| 29 | M61b | AIBrix KV cache offloading to host memory (`aibrix.kvCache`), and to a volume the pool's engines share (`kvCache.shared`, AIBrix's SHFS backend), on `images/vllm-aibrix-kvcache`. Done 2026-11-30: M61b 2/2 on one L4; M61c 2/2 on Filestore, two replicas on a time-sliced L4 (with `gpuFraction` on timeslice and mps, added for it) and a recreated node reading the volume. InfiniStore, the other shared backend, needs RDMA end to end (deferred.md) | GKE GPU lane |
| 30 | M62 | Data Science Pipelines (Open Data Hub) as a pipeline provider: a `kubeflow-pipelines` class names a `DataSciencePipelinesApplication`, called through its kube-rbac-proxy with the operator's token. Done 2026-11-30: M62 2/2 against a DSPA on single-node OKD with Open Data Hub 3.6 (`okd-sno.sh dsp`), its Workflows on the platform's Argo, and again on single-node OpenShift 4.22.22 with OpenShift AI 3.5.4 (`OKD_SNO_DISTRO=ocp`) | OKD and OpenShift lanes |

Checked on GCE, 2026-11-30, and kept out: a TDX Confidential VM with nested virtualization on has
no VMX in the guest (no `/dev/kvm`), so no Kata, confidential or not, runs in a confidential VM;
an L4 VM with nested virtualization has `/dev/kvm` but no IOMMU groups, so `vfio-pci` cannot take
the GPU (error -22) and Kata GPU classes cannot run on GCE; Google's only bare-metal machines with
GPUs are Arm. Per-sandbox images on KubeVirt stay out: a VM sandbox from a caller's image is a Kata
class.

## Not building

Part 1's list (an out-of-tree contract, KubeVirt, NIM, KAI Scheduler, MultiKueue, a snapshot
location per class, changing an agent's class) was superseded on 2026-11-14 (Decisions). What
part 2 leaves out is recorded in [deferred.md](deferred.md), as a trigger row where a condition
can be checked and under "Not building" otherwise:

- AIBrix's gateway, StormService and RayClusterFleet; its InfiniStore KV cache, which needs RDMA
  (part 3 builds offloading to host memory and to a shared volume).
- Kubeflow Pipelines' multi-user mode (part 3 builds Data Science Pipelines as a provider).
- Kata's GPU and confidential classes (part 3 builds Firecracker).
- Harbor's compose tasks and an in-cluster image builder (part 3 builds both in Kata sandboxes).
- A Puter per tenant from a custom resource: AGPL would complicate a CNCF submission; it stays
  the adopter's example.
- An operator that installs any of these upstreams: bootstrap and the adopter do (D7).
- External classes for ManagedAgent harnesses; per-sandbox images on KubeVirt (Substrate classes
  take them since 2026-11-15, above).
