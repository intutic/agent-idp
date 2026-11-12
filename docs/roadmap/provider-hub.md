# Provider hub: direction

Agent-IDP composes upstreams behind `ManagedAgent`. Until now each backend has been an enum value
and a switch case, and nothing has said which backends a cluster really has. Two things follow
from that: the API accepts values it does not enforce (`sandbox.runtime: kata`, a `fractional`
GPU), and the fleet cannot place an agent by what a cluster can run.

The direction, decided on 2026-11-11, is the one Kubernetes took for storage, networking and
runtimes: a small core, **Class objects** that name a provider, a `Ready` status that says the
provider exists on this cluster, and clusters that advertise their classes for placement.

This file records what each surveyed project is for this platform, the Class contract, and the
order of work. [deferred.md](deferred.md) holds the trigger rows.

## The Class contract

A Class is a cluster-scoped object a platform admin writes, the way `MemoryClass` and
`HarnessClass` already are, and the way a StorageClass or GatewayClass is in Kubernetes.

- `spec.provider` names an in-tree provider, and is immutable.
- One block per provider carries its parameters; exactly the block matching `provider` is set.
- `status.conditions[Ready]` is true only when the provider's backend exists on this cluster.
  A class that is declared and not Ready is visible as such; it is never silently a no-op.
- An object that names a class is checked twice: at admission (the class exists and fits) and
  at reconcile (the class is Ready). Reconcile is the one that counts, because fleet spokes run
  without admission webhooks.
- A `FleetCluster` asserts the classes it offers, and a placement only chooses clusters that
  assert the class an agent names.

The first Class is `SandboxClass`, with two providers: `agent-sandbox` (a RuntimeClass) and
`substrate` (an Agent Substrate sandbox class in its own worker pool).

Out-of-tree providers are not built yet. When someone else writes a provider, the precedent is
Cluster API's, which vm-api also uses: a versionless reference to a provider-owned object
(`apiGroup`, `kind`, `name`), a contract label on the provider's CRD, and a small status
contract the core reads without importing the provider.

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
| 6 | | Refuse the hardware fields nothing honours; KubeRay 1.7.2. Kueue on serving, cohorts and a RayJob runner declined, DRA and GPU-model matching wait for the GPU lane (Decisions) | Done for the local parts |
| 7 | | A read-only inventory of the upstreams (`kubectl get platforminventory cluster -o yaml`): API served, controller Available, version. Managed/Unmanaged declined (Decisions) | Yes |
| 8 | | Coexist with a `DataScienceCluster` | No: ODH's non-OpenShift mode targets AWS, Azure and CoreWeave, not kind (2026-11-12) |
| 9 | | Run on OpenShift | No |
| 10 | | vCluster as a fleet spoke. Spiked 2026-11-12: joins over OCM, runs gVisor, no Substrate (Decisions) | Yes |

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
  An "Unmanaged" switch for one upstream returns with slice 8, if Open Data Hub's Kueue conflicts
  with this chart's.

### No Kueue on serving, no cohorts, no RayJob runner yet — 2026-11-12

- Decision: slice 6 ends with the hardware refusals and KubeRay 1.7.2. Model pools and sandboxes
  get no Kueue queue label; tenants get no cohorts; builds get no RayJob runner.
- Rationale: a tenant's `maxGPUs` already bounds serving through the Workspace's ResourceQuota on
  `requests.nvidia.com/gpu`, and Kueue on a RayService fights its scale-to-zero (charts/agent-idp
  README); sandboxes use no GPUs. Cohorts need a tenant group, which the API does not have. No
  build method needs a Ray cluster: Unsloth and OpenRL run as Argo steps. Each returns when its
  consumer does: a tenant group, a Ray-native build method. DRA and matching GPU models wait for
  the GPU lane.

### Hardware the platform cannot honour is refused — 2026-11-12

- Decision: `hardware.fractional` other than `none` and `tpu-*` accelerators are refused by the
  API (CEL, so spokes without webhooks refuse them too). The GPU model in `gpu-*` stays accepted
  and is not yet matched to nodes; that waits for the GPU lane, with the node label made a chart
  setting (GKE's `cloud.google.com/gke-accelerator` and the GPU Operator's
  `nvidia.com/gpu.product` differ).
- Rationale: nothing read `fractional`; a TPU pool served on CPU on the standalone engines and
  asked Ray for NVIDIA GPUs. A value the API accepts and ignores is a defect here. Matching GPU
  models can only be gated on a GPU node, which costs cloud spend.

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
  The relay admits a server only to its own namespace's atespace. It carries sandbox traffic
  through the manager; it moves to its own Deployment when that shows in the manager's CPU or
  memory.

## Not building

- An out-of-tree provider contract, a provider inventory object, a sandbox-provider conformance
  suite: when a provider exists that this repository does not own.
- KubeVirt directly, NIM as a serving engine, KAI Scheduler, MultiKueue: no workload asks for
  them. Slice 6 looks at the last three again.
- A snapshot location per class: Substrate has one object store per install.
- Changing an agent's class in place: `className` is immutable until kagent's behaviour on a
  changed pool is known.
