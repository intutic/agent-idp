# Sandbox classes

A `SandboxClass` names where an agent's harness runs, the way a StorageClass names where a
volume comes from. A platform admin writes the classes; an agent picks one with
`spec.sandbox.className`. The direction behind it is in
[provider-hub.md](../roadmap/provider-hub.md).

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: support
spec:
  harness: {type: Declarative, systemMessage: "You answer support questions."}
  model: {backend: ExternalAPI, provider: anthropic, model: claude-sonnet, apiKeySecret: anthropic-key}
  sandbox:
    className: substrate-gvisor
```

Without a `className`, nothing changes: `sandbox.enabled` and `sandbox.runtime` decide, as before.

## Providers

| Provider | Where the harness runs | Agents that can use it |
|---|---|---|
| `agent-sandbox` | A Sandbox pod under `agentSandbox.runtimeClassName` | Custom and HarnessClass harnesses (`sandbox.enabled: true`) |
| `substrate` | An Agent Substrate actor, through kagent 1.0, in a WorkerPool of `substrate.sandboxClass` (`gvisor` or `microvm`) | Declarative harnesses, and Custom or HarnessClass harnesses that run as kagent byo Harnesses (`sandbox.enabled: false`, a digest-pinned image, see [byo-harness.md](byo-harness.md)) |
| `external` | A provider outside the core, on the [Sandbox Provider Contract](../spec/sandbox-provider-contract.md) (KubeVirt VMs, say) | None: Native sandbox services only (below) |

Admission sets `sandbox.enabled` from the class when the agent leaves it unset, and refuses an
agent the class cannot run, saying what to change. A Declarative agent cannot use an
`agent-sandbox` class, since kagent runs it; an External agent names no class.

The chart installs two classes (values `sandboxClasses`): `gvisor` (agent-sandbox under the
`gvisor` RuntimeClass) and `substrate-gvisor`.

## A Substrate class's pools

Each agent namespace already has one WorkerPool, the default every kagent agent runs in. For
each Substrate class an agent in the namespace names, the namespace's Workspace adds a pool
named `<default pool>-<class>` (so `kagent-default-substrate-gvisor`), with its own
NetworkPolicy, and deletes it once no agent names the class. A class name is at most 40
characters for that reason.

The Workspace reports these pools in its `SandboxClassPoolsReady` condition, separately from
`Ready`: a class pool that cannot start does not take the namespace's default pool down with it.
A pool is created only while its class is Ready, and deleted only when no agent in the namespace
names the class: a class being edited, or one that stops being Ready, keeps the pool its agents
run in.

`substrate.workerImage` must match the class (`ateworker-gvisor` or `ateworker-microvm`). Left
empty, it takes the image of kagent's own pool, which is valid only when that pool runs the same
class. `substrate.sandboxConfig` names a Substrate `SandboxConfig`; empty takes kagent's pool's
when that pool runs the same class, else the class's default (the one annotated
`sandboxconfig.ate.dev/is-class-default`).

A `microvm` class needs nodes with `/dev/kvm` (bare metal or nested virtualisation); Substrate's
workers request the `ate.dev/kvm` device. The kind lane has none, so such a class is not Ready there.

## Ready

A class is `Ready` only on a cluster where its backend is installed:

- `agent-sandbox`: the SandboxClaim API is served and the RuntimeClass exists. A class that
  asserts `isolation: Sandboxed` over a RuntimeClass whose handler is `runc` or `crun` is not
  Ready: say `HostKernel`, or name a sandboxing RuntimeClass.
- `substrate`: the WorkerPool API is served, the SandboxConfig resolves, the worker image fits,
  and for `microvm` at least one node offers `ate.dev/kvm`.
- `external`: the provider's template and sandbox kinds are served and their CRDs carry the
  contract label (`sandbox.agentidp.io/v1alpha1`), the template exists, and the controller its CRD
  names is Available (`ProviderNotInstalled`, `ContractMissing`, `TemplateMissing`,
  `ProviderControllerUnavailable`). `PlatformInventory` lists each external class under
  `status.providers`.

The check runs on every change to the class and every few minutes after.

```
$ kubectl get sandboxclasses
NAME               PROVIDER        ISOLATION   READY   AGE
gvisor             agent-sandbox   Sandboxed   True    2m
substrate-gvisor   substrate       Sandboxed   True    2m
```

An agent naming a class that is missing, not Ready, the wrong provider for its harness, or not
permitted for its tenant (below) reports it and waits: in `SandboxReady` when the harness runs in
agent-sandbox, and in `HarnessReady` and `NetworkReady` when it runs through kagent
(`SandboxClassNotFound`, `SandboxClassNotReady`, `SandboxClassProviderMismatch`,
`SandboxClassIsolationDenied`). That check runs where the agent runs, so it holds on fleet member
clusters, which run without admission webhooks. Admission warns about a class that is not Ready
rather than refusing the agent: readiness belongs to one cluster, and a class applied a moment
before its agent has not been checked yet. Editing a class keeps it Ready until it is checked
again, so its agents do not stop meanwhile.

Admission refuses a new agent naming a class that does not exist. It only warns when the agent is
placed (its class lives on the member clusters; there `sandbox.enabled` is left for you to set,
since the hub cannot tell which provider the class has) and when an existing agent is updated after
its class was deleted, so the agent can still be edited and deleted.

## In a fleet

A FleetCluster lists the classes its cluster runs in `spec.sandboxClasses`, and an agent naming a
class is placed, and kept, only on clusters listing it. A member installs its classes from its
own chart; on OCM it also claims the ones Ready there, and new agents naming an asserted class
the member does not report Ready are not placed there. See [fleet.md](fleet.md#placing-an-agent).

## Sandbox services on a class

A `SandboxService` ([trueforge.md](trueforge.md#the-platform-as-trueforges-sandbox)) may name a
class in `spec.className`:

- On an `agent-sandbox` class each sandbox is a pod under the class's RuntimeClass, as written, in
  place of `runtime` (a Kata class, say). Everything else is as without a class, `egressCIDRs` and
  any image included.
- On a `substrate` class each sandbox is an Agent Substrate actor in the class's pool in the
  service's namespace, which needs a Workspace, as agents on the class do:

- An idle sandbox is suspended after a quarter of `idleTTLSeconds` (at most five minutes). Its
  memory, running processes and files are kept, and the next command resumes it, in well under a
  second on kind. It is deleted once idle for `idleTTLSeconds`. Substrate suspends nothing by
  itself; the service's server does both.
- `maxSandboxes` counts suspended sandboxes too. `sandbox_seconds` is billed only while one runs.
- `image` must be pinned by digest (`image@sha256:...`): Substrate runs only pinned images. On kind,
  push it to `localhost:5001` first, as [M54's spec](../../test/e2e/m54_sandbox_service_substrate_test.go) does.
- Not available on a `substrate` class: `egressCIDRs` (an actor's egress is by hostname, through
  Substrate's gateway; none is the default, as without `egressCIDRs`), `codeMode` (an actor opens no
  raw TCP to the NATS), a `runtime` other than the default, an image not pinned by digest. The
  service reports `Invalid` and says which.
- A Native service ([harbor.md](harbor.md#on-an-agent-substrate-class)) works on a `substrate`
  class too: each sandbox is an actor from a template per image the server makes, images by
  digest, `native.user` and `native.egress` as Substrate can express them (the daemon drops to the
  sandbox user; egress by hostname).
- On an `external` class ([the contract](../spec/sandbox-provider-contract.md)), a Native
  service's sandboxes are objects of the provider's sandbox kind, made from the class's template;
  the provider runs a machine serving the exec daemon for each. The server deletes one after its
  TTL of no use. The service's NetworkPolicies apply to the pods the provider labels, and
  `native.user`, `native.egress` and `resources` pass to the provider. A TrueForge service and
  `codeMode` are refused (`Invalid`); a caller's `image` reaches the provider, which may refuse it
  (a VM boots a disk): the sandbox then answers 503 with the provider's reason.
- `className` is fixed for the service's lifetime.

How it is wired:

- The operator calls Substrate's API as its own pod certificate. Substrate's install makes that
  identity a bootstrap owner and admits it at the router (`hack/kind/install-kagent-v1.sh`, chart
  value `kagent.substrateSandboxes.enabled`). For each service it creates the namespace's atespace,
  grants the server `editor` on it, and creates the service's ActorTemplate (a new one when the
  spec or the daemon token changes: templates are immutable). It labels the namespace
  `ate.dev/api-access=true`, which ate-system's NetworkPolicy requires of API callers.
- Each server calls Substrate's API with its own service-account token, and reaches its actors
  through the relay (Deployment and Service `agentidp-substrate-relay`: the operator's binary and
  service account, so the operator's identity, in pods of its own). The router admits only the
  identities its install lists, and every server has its own, so the relay is the one listed: it
  admits a server only to actors in its own namespace's atespace. It sends at most 20 TokenReviews
  a second for tokens it has not seen (a burst of 40); past that it answers 429, so a stream of junk
  tokens costs the API server little.
- kagent makes an atespace for every namespace that runs an agent and never deletes one. The
  operator's atespace sweeper deletes, every ten minutes, the atespaces of namespaces that no longer
  exist, once they are ten minutes old and hold nothing but their access policy. One that still
  holds actors or templates is logged (`Kept atespaces of deleted namespaces`) and left for the
  admin.
- Deleting the service deletes its actors, then its templates and the server's role, before the
  service goes (finalizer `platform.agentidp.io/substrate-actors`).
- The exec daemon reaches each actor as a digest-pinned image volume (chart value
  `sandboxService.substrateExecImage`; bootstrap pushes it to kind-registry).

## Isolation

`isolation` is the admin's statement of what a class's sandboxes share with the node:
`Sandboxed` (the default) or `HostKernel`. A Tenant whose `isolationMode` is not `namespace`
may only use `Sandboxed` classes: admission refuses the agent, and on a cluster without
admission (a fleet member) the agent reports `SandboxClassIsolationDenied` and does not run.

## What cannot change

- A class's `provider` and `substrate.sandboxClass` are immutable, as a WorkerPool's class is.
- An agent's `className` cannot be added or removed. It may change to another class of the
  same provider (so `sandbox.enabled` stays as it is) on an agent without `placement`; anything
  else means recreating the agent.
  - On a `substrate` class, kagent starts new conversations in the new class's pool and keeps
    each running conversation on the pool it started in (checked on kind, 2026-11-14). The
    Workspace keeps that pool while a live session names it (`AgentSession.status.workerPool`),
    and its `SandboxClassPoolsReady` condition says `ClassPoolsDraining` until the last one
    ends. A conversation that starts while the move is under way waits until the agent is Ready
    on the new class.
  - On an `agent-sandbox` class, the agent's sandboxes are recreated under the new
    RuntimeClass; a hibernated (`Suspend`) workspace is not carried over.
  - A placed agent's class is fixed: the fleet would drop it from clusters that lack the new
    class before it could move.
- A `substrate` class's `snapshotLocation` (where its actors' snapshots go; empty uses the
  operator's `KAGENT_SNAPSHOT_LOCATION`) is immutable. It must use the same scheme as that default,
  because Substrate stores snapshots through one back-end per install, and may not contain a
  segment named `atespaces`. The class is not Ready otherwise.
- `className` and `sandbox.runtime` both pick a runtime, so an agent with a class leaves
  `runtime` at its default. A shared `sandbox.warmPool` runs its owner's runtime, so it cannot
  be combined with a class either.

## On OpenShift

Substrate classes need Agent Substrate installed with the extra steps in
[openshift.md](openshift.md#agent-substrate-and-kagent); the chart then renders the
`agent-substrate` SCC and the operator grants it to each Workspace namespace's workers. An
`agent-sandbox` class over gVisor does not run there (CRI-O 1.35); name a Kata RuntimeClass
instead. Such a class says so itself: on nodes that all run CRI-O older than 1.37 a class whose
RuntimeClass uses gVisor's `runsc` is not Ready (`RuntimeUnsupportedByNodeRuntime`).

## Kata Containers

Kata runs each sandbox in its own lightweight VM, so its nodes need `/dev/kvm` (bare metal, or
nested virtualisation). An `agent-sandbox` class names the RuntimeClass the cluster's Kata install
serves:

| Where | How Kata is installed | RuntimeClass |
|---|---|---|
| Any cluster with KVM nodes | `kata-deploy` Helm chart (`oci://ghcr.io/kata-containers/kata-deploy-charts/kata-deploy`) | `kata-qemu-runtime-rs` (its default shim) and `kata-<shim>` for each shim enabled |
| OpenShift | OpenShift sandboxed containers operator | `kata` |
| AKS | `--workload-runtime KataVmIsolation` (Azure Linux, Gen2 sizes with nested virtualisation) | `kata-vm-isolation` |
| GKE | `kata-deploy` on Ubuntu node pools created with `--enable-nested-virtualization` (N2 Intel; COS blocks its installer) | as kata-deploy |
| EKS | `kata-deploy` on bare-metal instances, or C8i/M8i/R8i with nested virtualisation | as kata-deploy |

```yaml
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxClass
metadata: {name: kata}
spec:
  provider: agent-sandbox
  isolation: Sandboxed
  agentSandbox: {runtimeClassName: kata-qemu-runtime-rs}
```

The chart's `sandboxClasses` carries this as a commented example. Agents and sandbox services that
use `sandbox.runtime: kata` instead map it with `operator.env.runtimeClassNames`
([openshift.md](openshift.md#sandboxes-under-kata)).

- kata-deploy labels the nodes it installs on, and its RuntimeClasses select them. A class whose
  RuntimeClass matches no node now stays Ready and says so in its message, so a node pool that
  scales from zero still gets its first pod.
- `sandbox.hibernation: Snapshot` keeps a sandbox's memory with GKE Pod Snapshots, which
  checkpoint gVisor sandboxes only. Under Kata the sandbox suspends like `Suspend`, keeping its
  workspace, and its `SandboxMemory` condition says why.
- In kind, whose nodes are containers, install Kata with `hack/kind/install-kata.sh` (on a KVM
  host: `hack/lanes/gce-kvm.sh kata`). It gives a kind node the three things its QEMU shims need
  and a container lacks:
  - the host's `vhost_vsock` and `vhost_net` loaded before the nodes start;
  - `/dev/shm` room, since QEMU backs guest memory there and Docker gives a node 64 MiB. Without
    it, `kata-qemu` timed out on vsock (kata-containers#5692);
  - D-Bus in each node, for `kata-qemu-runtime-rs`'s systemd cgroups. Without it: "systemd dbus
    error ... No such file or directory".

  Then every shim runs: M58 passed under `kata-qemu-runtime-rs`, `kata-qemu` and `kata-clh` on the
  GCE KVM lane (kata-deploy 4.3.1, 2026-11-29), and under `kata-qemu-runtime-rs` again with
  kata-deploy 4.4.0 the same day.
- **Firecracker** (`kata-fc`, amd64 only) shares no filesystem with its guest, so images reach it
  as block devices through containerd's devmapper snapshotter, which kata-deploy leaves to you
  (its `try-kata-fc.values.yaml`): a thin-pool per node and the snapshotter in containerd's
  config. `KATA_FC=1 hack/kind/install-kata.sh` does it for kind, where three more things were
  missing: kind builds containerd without the devmapper snapshotter (the script swaps in
  containerd's own release of the same version), a node has no `/dev/dm-N` nodes and no udev to
  make them, and kind's containerd discards image layers once unpacked for overlayfs, leaving
  devmapper nothing to unpack. M58 passed under `kata-fc` and its class passes all 13 checks and
  the images profile (GCE KVM lane, 2026-11-30). Its sandboxes' root filesystem is a block device,
  so a Docker daemon in one uses overlay2 rather than vfs.
- On arm64, kata-deploy enables only its QEMU shims. Kata's GPU and confidential-computing classes
  need hardware GCE does not offer to a VM (checked 2026-11-30: a TDX Confidential VM exposes no
  VMX to its guest, and an L4 VM with nested virtualization has no IOMMU groups for `vfio-pci`). A
  class can name their RuntimeClasses; the platform does not test them.

## Conformance

`make sandbox-conformance CLASS=<name>` checks any class against the
[contract's table](../spec/sandbox-provider-contract.md#conformance) through two Native services
on it, in the cluster your kubeconfig names, and writes `docs/conformance/sandbox/<class>.yaml`.
A Substrate class needs `NAMESPACE=<an onboarded namespace>` and `IMAGE=<image@sha256:...>`; the
image needs `sh` and `python3`.

| Class | Report | Result |
|---|---|---|
| `gvisor` (agent-sandbox) | [gvisor.yaml](../conformance/sandbox/gvisor.yaml) | all 13 checks and the images profile, kind, 2026-11-16 |
| `substrate-gvisor` | [substrate-gvisor.yaml](../conformance/sandbox/substrate-gvisor.yaml) | all 13 checks and the images profile, kind, 2026-11-16 |
| `substrate-microvm` | [substrate-microvm.yaml](../conformance/sandbox/substrate-microvm.yaml) | all 13 checks with KVM (GCE KVM lane), 2026-11-16 |
| `kata` (agent-sandbox, `kata-clh`) | [kata.yaml](../conformance/sandbox/kata.yaml) | all 13 checks and the images profile with KVM (GCE KVM lane, kata-deploy 4.3.1), 2026-11-16 |
| `kata-qemu-runtime-rs` (agent-sandbox, Kata's default shim) | [kata-qemu-runtime-rs.yaml](../conformance/sandbox/kata-qemu-runtime-rs.yaml) | all 13 checks and the images profile, in kind with KVM (GCE KVM lane, `hack/kind/install-kata.sh`), 2026-11-29, kata-deploy 4.4.0 |
| `kata-fc` (agent-sandbox, Firecracker) | [kata-fc.yaml](../conformance/sandbox/kata-fc.yaml) | all 13 checks and the images profile, in kind with KVM and devmapper (GCE KVM lane, `KATA_FC=1 hack/kind/install-kata.sh`), 2026-11-30, kata-deploy 4.4.0 |
| `kubevirt-ubuntu` (external, [KubeVirt](../../providers/kubevirt/README.md)) | [kubevirt-ubuntu.yaml](../conformance/sandbox/kubevirt-ubuntu.yaml) | all 13 checks with KVM (GCE KVM lane, M64), 2026-11-16; the images profile does not apply (a VM boots its template's disk) |
| `kubevirt-ubuntu`, arm64 without KVM | [kubevirt-ubuntu-arm64-emulated.yaml](../conformance/sandbox/kubevirt-ubuntu-arm64-emulated.yaml) | all 13 checks by emulation on kind on Apple silicon (Docker Desktop, M64 with `E2E_KUBEVIRT_EMULATION=1`, 35 minutes), with the provider's emulated CPU, 2026-11-29 |

The first Substrate run found two defects, both fixed: a NonRoot sandbox's daemon could not write
an upload into a directory it had handed to the sandbox user (it now keeps DAC_OVERRIDE and
FOWNER; commands still run without them), and `native.egress: Internet` sent Substrate an egress
policy it refuses (HTTP and TLS rules for every name on all ports), after which the create hung
on the cleanup of its own actor. Internet egress on Substrate is now HTTP on any port and TLS on
443 ([harbor.md](harbor.md#on-an-agent-substrate-class)).
