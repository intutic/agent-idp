# The KVM lane: Kata Containers on this Mac

kind under Docker Desktop has no `/dev/kvm` (Docker Desktop's kernel is built without KVM), so
nothing that boots a VM per sandbox can run there. The KVM lane is a Lima VM with nested
virtualization, running k3s, with Kata Containers from `kata-deploy`
([provider-hub.md](../roadmap/provider-hub.md), part 2, slice 13).

```bash
hack/lanes/kvm-up.sh      # Lima VM, k3s, kata-deploy, cert-manager, agent-sandbox, the chart
KUBECONFIG=/tmp/agentidp-kvm-kubeconfig.yaml E2E_SKIP_MANAGER_BUILD=true KIND_CLUSTER=none \
  go test -tags=e2e ./test/e2e/ -ginkgo.focus='M58:'
hack/lanes/kvm-down.sh    # stop and delete the VM
```

- **Needs** Apple M3 or later and macOS 15 or later (Lima's `vz` driver with
  `nestedVirtualization: true`), and `brew install lima`. The VM takes 6 CPUs and 12 GiB while it
  runs; stop the dev kind cluster's work first if memory is short.
- **Images** are copied from the dev kind cluster's node into k3s (both arm64), so run
  `hack/kind/bootstrap.sh` first.
- **What it installs**: the operator with its webhooks and nothing else of the platform
  (`hack/lanes/kvm-values.yaml`), enough for agent-sandbox classes on Kata.

## Checked on an M4 Pro, macOS 27.3 (2026-11-15)

- The guest has `/dev/kvm`; a pod under `kata-qemu` and under `kata-qemu-runtime-rs` boots in its
  own kernel (6.18.56, on a 6.8 node). M58 passes 2/2: a sandboxed harness on a Kata class runs,
  and a pod under the same RuntimeClass reports its own kernel.
- Two Kata settings are needed under Apple's nested virtualization, which `kvm-up.sh` writes as
  `config.d` drop-ins for both QEMU shims:
  - `cpu_features = ""`: the virtual CPU has no PMU, and QEMU refuses Kata's arm64 default
    `pmu=off` (`can't apply global host-arm-cpu.pmu=off: Property 'host-arm-cpu.pmu' not found`);
  - `reconnect_timeout_ms = 45000` for the Rust shim: a nested guest boots slower than its
    default wait for the in-VM agent (vsock `ECONNRESET` after ~10 s); the Go shim waits 45 s.
- `kata-deploy` 4.3.1 also creates the Cloud Hypervisor, Dragonball and OpenVMM RuntimeClasses on
  arm64, though their shims are amd64-only: a pod under one fails with
  `no runtime for "kata-clh-runtime-rs"`.

## Not run here yet

- **M53's microvm class** (Agent Substrate's microVMs) needs the whole platform on the lane:
  kagent and Substrate (which need the API server's `PodCertificateRequest`,
  `ClusterTrustBundle` and `ClusterTrustBundleProjection` gates), the gateway, mockllm and a
  Workspace. That is about the 19 GiB the dev kind cluster uses, more than this lane's 12 GiB beside
  it. It last passed on GKE's nested-virtualization lane (2026-11-12,
  [live-gke-lanes.md](live-gke-lanes.md)). Running it here means a 20 GiB lane with kind stopped.
