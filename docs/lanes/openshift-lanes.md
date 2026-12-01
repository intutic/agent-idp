# OpenShift lanes

The platform's OpenShift support ([openshift.md](../guides/openshift.md)) is checked on three
lanes, from cheapest to most complete ([provider-hub.md](../roadmap/provider-hub.md), part 2,
slice 14).

| Lane | What it is | What it checks | Cost |
|---|---|---|---|
| MicroShift (`hack/lanes/microshift-up.sh`) | The community MicroShift 4.22 build (`microshift-io/microshift`, OKD payload) in a Lima VM on this Mac: Ubuntu packages, CRI-O 1.35, Kindnet | OpenShift's API surface: SCCs and `restricted-v2`, Routes and the router, `openshift-dns`, CRI-O. Runs M59 | Free; 4 CPUs and 8 GiB while it runs |
| OpenShift Local (`hack/lanes/okd-crc.sh`) | `crc` 2.64 (OKD 4.22) on a GCE `n2` VM with nested virtualization | A whole OKD: OVN-Kubernetes, Open Data Hub, the chart as an adopter installs it | About US$0.40 an hour; on the user's word |
| Single-node OKD (`hack/lanes/okd-sno.sh`) | `openshift-install` bootstrap-in-place on a GCE `n2` VM with nested virtualization | What needs `/dev/kvm` on OpenShift, and what needs a real OKD install: Kata, Agent Substrate and its sandbox services, metering. Runs M59, M58, M54 and sandbox conformance | About US$0.45 an hour; on the user's word |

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

## Single-node OKD on GCE

```bash
CONFIRM=yes hack/lanes/okd-sno.sh up     # boot image, network, VM, the install (about an hour)
hack/lanes/okd-sno.sh tunnel             # the API on localhost:6443 and the lane registry on
                                         # localhost:5001, reconnecting, until interrupted
hack/lanes/okd-sno.sh wait               # every ClusterOperator Available, the release applied
hack/lanes/okd-sno.sh prepare            # storage, CustomNoUpgrade gates, CRI-O low ports, a registry
hack/lanes/okd-sno.sh images             # the platform's images, built on the node
hack/lanes/okd-sno.sh substrate          # SCCs, then kagent 1.0 with Agent Substrate
hack/lanes/okd-sno.sh platform           # cert-manager, agent-sandbox, the chart
hack/lanes/okd-sno.sh kata               # kata-deploy 4.4.0 with its SELinux policy, runtime-rs only
hack/lanes/okd-sno.sh down               # deletes everything up created
```

For Data Science Pipelines (M62 against a DSPA), `dsp` replaces `substrate` and `platform`, and
`prepare` can skip Substrate's node changes. `OKD_TREE` builds uncommitted work:

```bash
OKD_SUBSTRATE=0 hack/lanes/okd-sno.sh prepare
OKD_TREE=$(git stash create) hack/lanes/okd-sno.sh images   # or HEAD
hack/lanes/okd-sno.sh dsp                # Kueue, Argo, the chart, Open Data Hub 3.6, a DSPA in dsp-lane
E2E_KFP_DSPA=dsp-lane/dspa E2E_SKIP_MANAGER_BUILD=true go test -tags=e2e ./test/e2e/ -ginkgo.focus=M62:
```

`OKD_SNO_DISTRO=ocp` installs OpenShift (`OCP_VERSION`, from mirror.openshift.com) in place of
OKD, with a Red Hat pull secret, and `dsp` then installs OpenShift AI (`rhods-operator` from
`redhat-operators`, its default channel) in place of Open Data Hub, with no image mirrors. Its VM,
state directory and kubeconfig carry `ocp` in place of `okd`; pass the variable to every step:

```bash
OKD_SNO_DISTRO=ocp PULL_SECRET_FILE=~/.redhat-pull-secret.json CONFIRM=yes hack/lanes/okd-sno.sh up
OKD_SNO_DISTRO=ocp hack/lanes/okd-sno.sh tunnel   # and wait, prepare, images, dsp, down as above
```

The installer embeds the pull secret in the ignition, so it sits in the lane's boot image and
bucket until `down` deletes both. A new cluster runs on a 60-day evaluation, and OpenShift AI on
its trial. Run on 2026-11-30: OpenShift 4.22.22, OpenShift AI 3.5.4 (`stable-3.x`), M62 2/2.

`prepare` reboots the node (its MachineConfig), and the cluster then keeps the `CustomNoUpgrade`
feature set Substrate needs, which blocks its upgrades for good: the lane is for one run, torn down
the same day. Run the tunnel in its own terminal and restart it after `prepare`, which adds the
registry forward.

The gate, with the tunnel up:

```bash
export KUBECONFIG=/tmp/agentidp-okd-sno-kubeconfig.yaml
E2E_SKIP_MANAGER_BUILD=true KIND_CLUSTER=none CERT_MANAGER_INSTALL_SKIP=true \
  go test -tags=e2e ./test/e2e/ -ginkgo.focus='M59:|M58:'
E2E_IMAGE_REGISTRY=localhost:5001 E2E_SKIP_MANAGER_BUILD=true KIND_CLUSTER=none CERT_MANAGER_INSTALL_SKIP=true \
  go test -tags=e2e ./test/e2e/ -ginkgo.focus='M54:'
go run ./cmd/sandbox-conformance --class kata-qemu-runtime-rs --caller-image docker.io/library/python:3.12 \
  --out docs/conformance/sandbox/okd
go run ./cmd/sandbox-conformance --class substrate-gvisor --namespace <an onboarded namespace> \
  --image localhost:5001/<image>@<digest> --out docs/conformance/sandbox/okd
```

M54 runs on its own: `E2E_IMAGE_REGISTRY` makes it copy its image into the lane registry, which
atelet pulls from by ClusterIP, but M58 would then look for its harness image there, and `images`
put that one in CRI-O's storage. The Kata conformance class is a `SandboxClass` on
`kata-qemu-runtime-rs` that the run creates by hand.

Run end to end on 2026-11-29 (OKD 4.22.0-okd-scos.10, CRI-O 1.35.5, kernel 6.12, n2-custom-8-40960):
the VM to an installed cluster in an hour, the boot-disk swap scripted. **M59 4/4, M58 2/2 (a Kata
sandbox on guest kernel 6.18 over the node's 6.12), M54 4/4** (the hour-long `[long]` spec left
out): commands, uploads, suspend and resume, billing and clean-up of Substrate actors on OKD.
Sandbox conformance (`docs/conformance/sandbox/okd/`): Kata 14/14, the images profile included;
Substrate's gVisor 13/13 (the run gave no `--caller-image`, so its images profile was skipped; on
kind it passes).

Run again the same evening from a fresh VM with kata-deploy 4.4.0 and the scripted `kata` step
unaltered: the release deployed, **M59 4/4, M58 2/2**, Kata conformance 14/14 (the report in
`docs/conformance/sandbox/okd/` is that run's).

What the run found and fixed:

- **Postgres did not start under `restricted-v2`.** The chart's three Postgres Deployments (metering,
  LiteLLM, memory) mounted their volume at the data directory itself, which an assigned UID cannot
  `chmod`; each now keeps its data in a subdirectory (`PGDATA`). Every earlier OpenShift lane had
  those components off.
- **The operator gave up on usage-postgres at start.** One failed ping left metering off until the
  next restart, so a fresh install where the operator came up first billed nothing; it now retries
  for 40 seconds, inside its liveness probe.
- **The e2e probe policy admitted only `kube-system`'s DNS,** so probes could not resolve a Service
  on OpenShift; it admits `openshift-dns` on 5353 too.
- In the script: helm renders the Substrate SCC only with `--api-versions security.openshift.io/v1`
  (offline it cannot see the API), and stamps it as the release's so the chart adopts it; `kubectl
  create clusterrole` refuses the SCC verb `use`, so the roles are YAML; the tunnel reconnects
  (sshd is not up for minutes after the install reboots, and `prepare` reboots again) and reads the
  registry's address from a file, since the API is reachable only through that tunnel; `wait` also
  waits for the ClusterVersion, which trails the operators.
- **kata-deploy 4.3.1 could not finish on OKD.** Its SELinux policy let the CRI stage create CRI-O's
  drop-in (`/etc/crio/crio.conf.d`, `container_config_t`) but not append to it, so the stage and
  the release's hook failed; lane D hit the same wall by hand on 2026-11-13. Upstream fixed the
  policy in 4.4.0 (kata-containers#14139, #14140), and the lane now pins 4.4.0: on the second run
  that day the release deployed, wrote `99-kata-deploy` itself and labelled the node, with no
  hand-written handler.

Delete the VM, its disks, the image, the DNS zone and the lane NAT the same day (`down`).
