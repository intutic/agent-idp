# OpenShift lanes

The platform's OpenShift support ([openshift.md](../guides/openshift.md)) is checked on three
lanes, from cheapest to most complete ([provider-hub.md](../roadmap/provider-hub.md), part 2,
slice 14).

| Lane | What it is | What it checks | Cost |
|---|---|---|---|
| MicroShift (`hack/lanes/microshift-up.sh`) | The community MicroShift 4.22 build (`microshift-io/microshift`, OKD payload) in a Lima VM on this Mac: Ubuntu packages, CRI-O 1.35, Kindnet | OpenShift's API surface: SCCs and `restricted-v2`, Routes and the router, `openshift-dns`, CRI-O. Runs M59 | Free; 4 CPUs and 8 GiB while it runs |
| OpenShift Local (`hack/lanes/okd-crc.sh`) | `crc` 2.64 (OKD 4.22) on a GCE `n2` VM with nested virtualization | A whole OKD: OVN-Kubernetes, Open Data Hub, the chart as an adopter installs it | About US$0.40 an hour; on the user's word |
| Single-node OKD (runbook below) | `openshift-install` bootstrap-in-place on a GCE `n2` VM with nested virtualization | What needs `/dev/kvm` on OpenShift: Kata, Agent Substrate | As above; on the user's word |

## MicroShift

```bash
hack/lanes/microshift-up.sh    # Lima VM, MicroShift, cert-manager, agent-sandbox, the chart
KUBECONFIG=/tmp/agentidp-microshift-kubeconfig.yaml E2E_SKIP_MANAGER_BUILD=true KIND_CLUSTER=none \
  go test -tags=e2e ./test/e2e/ -ginkgo.focus='M59:'
hack/lanes/microshift-down.sh
```

The chart installs with `hack/lanes/microshift-values.yaml`: the API behind its passthrough Route,
NetworkPolicies on with the API server reached by CIDR (the script reads the CIDRs from the
cluster). Images come from the dev kind cluster's node, loaded into CRI-O's storage with podman.

Checked 2026-11-15 (M59, 4/4): the operator ran under `restricted-v2` with a user ID from its
namespace's range and logged that it detected OpenShift; the API answered `/healthz` through its
Route via the router; a `runtime: runc` SandboxService's sandbox resolved a name through
`openshift-dns`; a gVisor class reported `RuntimeUnsupportedByNodeRuntime` on CRI-O 1.35.11.

Found there: the chart's `agent-substrate` SCC carried `priority: 5`, so SCC admission gave it,
SELinux type `spc_t` included, to unrelated pods of any user allowed every SCC (a cluster-admin).
It has no priority now; Substrate's workers still reach it, since `restricted-v2` refuses them.

Not covered by MicroShift: OVN-Kubernetes (Kindnet here; whether it enforces NetworkPolicy was not
checked), OLM, Open Data Hub, Kata, Substrate. TopoLVM crash-loops without an LVM volume group;
nothing here uses volumes.

## OpenShift Local on GCE

```bash
CONFIRM=yes hack/lanes/okd-crc.sh up     # creates the VM and starts OKD (about 30 minutes)
hack/lanes/okd-crc.sh tunnel             # the API on localhost:6443, until interrupted
hack/lanes/okd-crc.sh down
```

```bash
hack/lanes/okd-crc.sh images             # builds the platform images on the VM, loads them into the node
hack/lanes/okd-crc.sh platform           # cert-manager, agent-sandbox and the chart (okd-values.yaml), through the tunnel
KUBECONFIG=/tmp/agentidp-okd-kubeconfig.yaml go test -tags=e2e ./test/e2e/ -ginkgo.focus='M59:'
```

Run end to end on 2026-11-15 (OKD 4.22 through crc 2.64.0, CRI-O 1.35.5, n2-standard-8): **M59
4/4**, the same specs the MicroShift lane runs, on a full OKD with OVN-Kubernetes: the operator
under `restricted-v2` with an ID from its namespace's range, the API through its passthrough Route,
a runc sandbox resolving a name through openshift-dns, and a gVisor class reported unrunnable on
CRI-O 1.35. What the run found, now in the script:

- `platform` refuses to run unless its kubeconfig names the tunnel (`https://127.0.0.1:6443`) and
  the cluster serves SecurityContextConstraints: the ambient context may be a real cluster.
- `images` builds detached on the VM and polls: IAP drops a long silent SSH session.
- podman reads the repository's re-include `.dockerignore` differently from Docker (it left
  `cmd/` out of the build context); the VM's checkout is a `git archive`, so `images` drops it there.
- crc's user-mode networking puts the node on `127.0.0.1:2222`, not `crc ip`'s port 22.
- The VM has no external IP: `up` creates the Cloud NAT it needs (shared with `gce-kvm.sh`), and
  `down` removes it once no lane VM is left.

The traps of lane C ([live-gke-lanes.md](live-gke-lanes.md)) still apply: the user must linger for
`crc` to outlive the SSH session, and a restarted VM needs `crc stop` then `crc start`.

## Single-node OKD on GCE (runbook)

Lane D ([live-gke-lanes.md](live-gke-lanes.md)) installed it by hand, and two of its steps are a
person's: swapping the boot disk at the install's reboot, whose serial-console line is not printed,
and the `CustomNoUpgrade` feature set Substrate needs, which blocks the cluster's upgrades for
good. In order:

1. `openshift-install` 4.22 `single-node-ignition-config` with platform `none` and
   `bootstrapInPlace.installationDisk` set to the second disk's `/dev/disk/by-id/google-<name>`.
2. The ignition embedded into the SCOS live ISO (`coreos-installer iso ignition embed`), the ISO
   turned into a raw-disk `tar.gz` and a GCE image.
3. An `n2` VM with nested virtualization booting that image, with a second `pd-standard` disk.
4. At the install's reboot, the VM's boot disk swapped to the second disk.
5. A private Cloud DNS zone for `api`, `api-int` and `*.apps`.
6. Then the cluster as an adopter has it: kata-deploy, kagent and Substrate per
   [openshift.md](../guides/openshift.md).

Delete the VM, its disks, the image, the DNS zone and any lane registry and NAT the same day.
