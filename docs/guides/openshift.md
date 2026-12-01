# Running on OpenShift

The chart installs on OpenShift and OKD with Helm, under the default `restricted-v2` security
context constraints. There is no OLM bundle ([provider-hub.md](../roadmap/provider-hub.md),
Decisions). Checked on OKD 4.22 on 2026-11-13, on OpenShift Local and on a single-node OKD
cluster: the operator, MinIO, Dex and cert-manager ran with user IDs from their namespace's
range, the API answered through its Route, the admission webhooks served, and TrueForge
`SandboxService`s ran commands in sandboxes under `runc`, Kata and Agent Substrate.

## How this is tested

| What | Lane | Last run |
|---|---|---|
| `restricted-v2` with the namespace's IDs, the Route to the API, DNS through `openshift-dns`, gVisor reported on CRI-O 1.35 | MicroShift on this Mac, and OKD 4.22 through OpenShift Local on GCE (M59, `hack/lanes/okd-crc.sh`) | 2026-11-15 |
| OVN-Kubernetes and the API-server egress policy, MinIO and Dex, Open Data Hub 3.6 and its Kueue `Unmanaged` | OpenShift Local on GCE (lane C) | 2026-11-13 |
| Webhooks, Kata through `runtimeClassNames` and as a sandbox class, kagent and Agent Substrate, Substrate sandbox services (commands, suspend and resume, billing), metering's Postgres under `restricted-v2`, sandbox conformance on Kata and Substrate's gVisor | Single-node OKD on GCE (M59, M58, M54, `hack/lanes/okd-sno.sh`) | 2026-11-29 |

The lanes and their scripts are in [openshift-lanes.md](../lanes/openshift-lanes.md).

## What the platform does on its own

- **User and group IDs.** On a cluster that serves `security.openshift.io/v1`, the operator
  leaves `runAsUser`, `runAsGroup` and `fsGroup` unset on the pods it renders (sandbox servers,
  sandboxes, a pool's model sync), and the chart does the same for MinIO and Dex. The SCC assigns
  them from the namespace's range. The operator logs `OpenShift detected` at start.
- **A Route to the API.** `apiServer.route.enabled: true` renders a passthrough Route, so TLS
  ends at the API itself. Leave `route.host` empty to let the router name it.
- **DNS.** Every NetworkPolicy the platform writes admits OpenShift's DNS (namespace
  `openshift-dns`, port 5353 behind the `dns-default` Service) beside CoreDNS in `kube-system`.
- **Agent Substrate's workers.** The chart renders the `agent-substrate` SCC
  (`kagent.openshiftWorkerSCC`), and the operator lets each Workspace namespace's Substrate
  workers (ServiceAccount `ateworker`) use it. The SCC has no priority, so it is never chosen
  over `restricted-v2` for a pod that `restricted-v2` admits (before 2026-11-15 it had priority 5,
  and a cluster-admin's unrelated pods could get its `spc_t` SELinux type). See [Agent Substrate and kagent](#agent-substrate-and-kagent).
- **Webhooks.** With cert-manager installed (its release manifests run under `restricted-v2`), the
  admission webhooks serve as on any cluster.

## What you set

OpenShift's network plugin, OVN-Kubernetes, serves no `CiliumNetworkPolicy`. The pods that read
the Kubernetes API (sandbox servers, endpoint pickers, runtime connectors) need a plain
NetworkPolicy to the API server's endpoints instead, on their port (6443 on OpenShift, not 443):

```bash
kubectl -n default get endpointslice -l kubernetes.io/service-name=kubernetes \
  -o jsonpath='{range .items[*].endpoints[*]}{.addresses[0]}{"\n"}{end}'
```

```yaml
networkPolicy:
  apiServerEgress:
    mode: cidr
    cidrs: ["192.168.126.11/32"]   # one /32 per address above
    port: 6443
apiServer:
  externalURL: https://agentidp-api-agentidp-system.apps.example.com
  route: {enabled: true}
dex:
  enabled: true
  connectors: [...]                # Dex will not start without connectors or devUsers
```

Left at `mode: cilium`, the operator logs an error at start and those resources fail to
reconcile, each naming `CiliumNetworkPolicy`. The chart refuses to render with `dex.enabled` and
neither `dex.connectors` nor `dex.devUsers`.

## Beside Open Data Hub or OpenShift AI

The platform runs beside an Open Data Hub 3.6 operator and its `DataScienceCluster`.
`kubectl get platforminventory cluster -o yaml` lists it as `open-data-hub`: whether
`DataScienceCluster` v3 is served and whether `openshift-operators/opendatahub-operator-controller-manager`
is Available. The platform creates no Open Data Hub objects and reads none.

Open Data Hub 3.6 refuses its Kueue component as `Managed` ("no longer supported"). The choice
is `Removed` or `Unmanaged`; `Unmanaged` means Red Hat's Kueue operator (OLM package
`kueue-operator`) runs Kueue and Open Data Hub configures it. Both were checked. With
`Unmanaged` (Kueue operator 1.5.1), the platform's Kueue use works unchanged: `kueue.enabled`
and `operator.env.kueueEnabled` create the platform's ResourceFlavor, ClusterQueues and
LocalQueues against that Kueue (it serves `kueue.x-k8s.io/v1beta2`), a tenant's queue admitted
a pipeline pod, and the `DataScienceCluster` stayed Ready. Two things differ from upstream Kueue:

- Red Hat's Kueue manages only namespaces labelled `kueue.openshift.io/managed=true`. Elsewhere a
  queued pod runs at once, outside every quota. The chart labels the pipelines namespace.
- Leave Open Data Hub's `autoCreateQueues` off (its default): on, it creates a ClusterQueue and
  LocalQueues named `default`, the names the chart's own fallback queue uses.

`PlatformInventory` finds Kueue's controller where Red Hat's operator runs it
(`openshift-kueue-operator/kueue-controller-manager`) as well as where bootstrap installs it.

**Data Science Pipelines.** A `kubeflow-pipelines` PipelineClass can run builds on a
DataSciencePipelinesApplication ([pipeline classes](pipeline-classes.md#data-science-pipelines-on-open-data-hub-or-openshift-ai)).
Open Data Hub's own Argo and another cannot share a cluster. Open Data Hub 3.6 takes over the
Argo CRDs and the `argo-cluster-role` and `argo-aggregate-to-*` ClusterRoles, and its
`aipipelines` stops at `ArgoResourcesNotOwned` when another install made them. So set the
DataScienceCluster's `aipipelines.argoWorkflowsControllers` to `Removed` and leave the chart's
`argo.instanceID` empty: the platform's Argo (`ARGO_WORKFLOWS_VERSION`, v4.1.6) runs the DSPA's
Workflows, which were built for its 3.6.12.

Checked on single-node OpenShift 4.22.22 with OpenShift AI 3.5.4 (`rhods-operator`, channel
`stable-3.x`) and on single-node OKD 4.22 with Open Data Hub 3.6 (M62, 2026-11-30). On OpenShift
AI every DSPA pod runs on Red Hat's images, the metadata Envoy included. OKD has no pull secret
for `registry.redhat.io`: the lane mirrors kube-rbac-proxy and MariaDB to OKD's and Software
Collections' public builds with an ImageTagMirrorSet, and the metadata Envoy (the dashboard's;
builds do not use it) stays unpulled there.

OpenShift AI 3.5 needs more CPU than Open Data Hub: its operator runs three replicas that ask
500m each, and its data science gateway (istiod and two kube-auth-proxy replicas) asks 1.6 CPU.
On one 8-vCPU node that left the DSPA's scheduled-workflow controller unscheduled. The lane
lowers the operator's request with the Subscription's `config.resources`. Red Hat's documented
minimum is larger than one such node anyway.

## Sandboxes under Kata

OpenShift sandboxed containers serves Kata as the RuntimeClass `kata`, which is what
`runtime: kata` names: nothing to set. Where Kata comes from upstream kata-deploy, its
RuntimeClasses have other names; map the runtime to one:

```yaml
operator:
  env:
    runtimeClassNames: {kata: kata-qemu-runtime-rs}
```

The map applies to agents' `sandbox.runtime` and to a `SandboxService`'s `runtime` alike. Checked
on single-node OKD 4.22 with kata-deploy 4.3.1: a `SandboxService` with `runtime: kata` ran its
sandbox under `kata-qemu-runtime-rs` (guest kernel 6.18 on a 6.12 host), under `restricted-v2`
with the namespace's user, `/workspace` writable. On OKD, kata-deploy needs care that OpenShift
sandboxed containers handles itself:

- its service accounts need the `privileged` SCC and the chart's `selinux.enabled: true`: its
  installer runs unprivileged in both of its modes, so an enforcing node needs its SELinux policy;
- use kata-deploy 4.4.0 or later. 4.3.1's policy let its CRI stage create CRI-O's drop-in under
  `/etc/crio/crio.conf.d` (labelled `container_config_t` on OKD) but not append to it, so the stage
  failed and the Helm release with it (kata-containers#14139, fixed in 4.4.0). With 4.4.0 the
  release deploys, writes `99-kata-deploy` and labels the node on its own, as
  `hack/lanes/okd-sno.sh kata` checks (2026-11-29);
- the Go shim's pods were killed as soon as they started (CRI-O 1.35 reported the sandbox not
  ready); the Rust shim (`kata-qemu-runtime-rs`) works.

OKD's CentOS Stream CoreOS ships no sandboxed-containers extension, so on OKD kata-deploy is the
only route; on OpenShift Container Platform use the sandboxed containers operator.

## gVisor

gVisor does not run under OpenShift's CRI-O 1.35 (OKD 4.22). `runsc` refuses the SELinux label
CRI-O gives every container ("SELinux is not supported"); blanking it in a wrapper got the
sandbox to boot, but CRI-O never finished creating the pod. gVisor's own CRI-O instructions
(`runtime_type = "vm"` with `containerd-shim-runsc-v1`) need CRI-O 1.37. Use Kata, or Agent
Substrate's gVisor class, which runs gVisor itself rather than through CRI-O.

## Agent Substrate and kagent

kagent 1.0 and Agent Substrate install with `kagent install` (as
`hack/kind/install-kagent-v1.sh` runs it) and run on OKD 4.22, with these additions:

1. **PodCertificateRequest and ClusterTrustBundle.** Substrate's identity needs the
   `certificates.k8s.io/v1beta1` API and three Kubernetes feature gates that OpenShift 4.22 does
   not turn on. The only way is the `CustomNoUpgrade` feature set, which permanently blocks the
   cluster's upgrades, plus an unsupported API server override:

   ```bash
   oc patch featuregate cluster --type merge -p '{"spec":{"featureSet":"CustomNoUpgrade",
     "customNoUpgrade":{"enabled":["PodCertificateRequest","ClusterTrustBundle","ClusterTrustBundleProjection"]}}}'
   oc patch kubeapiserver cluster --type merge -p '{"spec":{"unsupportedConfigOverrides":
     {"apiServerArguments":{"runtime-config":["certificates.k8s.io/v1beta1=true"]}}}}'
   ```

   The node reboots. Until OpenShift enables these, Substrate on OpenShift is a test setup.
2. **Low ports.** Substrate's API server binds 443 as a non-root user, which containerd allows by
   default and CRI-O does not. Give CRI-O `default_sysctls = ["net.ipv4.ip_unprivileged_port_start=0"]`
   (a MachineConfig drop-in under `/etc/crio/crio.conf.d/`).
3. **SCCs.** Grant before `kagent install`:

   | ServiceAccount | SCC | Why |
   |---|---|---|
   | `ate-system/atelet` | `agent-substrate` (this chart) | root, host paths, the kubelet's device-plugin socket; SELinux type `spc_t` |
   | `ate-system/rustfs`, `ate-system/k8s-credential-provider` | `nonroot-v2` | fixed non-root user IDs |
   | every ServiceAccount in `kagent` | an SCC like `anyuid` that also allows `seccompProfiles: [runtime/default]` | kagent's bundled PostgreSQL runs as root with a seccomp profile |
   | `kagent/kagent-default` | `agent-substrate` | kagent's own WorkerPool |

   The platform grants `agent-substrate` to every Workspace namespace's workers itself. Install
   the chart before `kagent install` so the SCC exists, or apply it from
   `charts/agent-idp/templates/operator/substrate-scc.yaml`.
4. **Storage.** kagent's PostgreSQL and Substrate's object store need a default StorageClass.

Checked on single-node OKD 4.22: every Substrate and kagent pod ran, kagent's WorkerPool and a
Workspace's pools became Ready, and a `SandboxService` on the `substrate-gvisor` class ran a
command in an actor through the operator's relay. The `microvm` class registers its KVM device
on nodes with `/dev/kvm`; it was not run.
