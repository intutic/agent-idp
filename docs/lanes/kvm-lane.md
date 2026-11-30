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
- Again with kata-deploy 4.4.0 on 2026-11-29: both QEMU shims boot their pods (guest 6.18.62 on a
  6.8 node) with the same two drop-ins.
- Two Kata settings are needed under Apple's nested virtualization, which `kvm-up.sh` writes as
  `config.d` drop-ins for both QEMU shims:
  - `cpu_features = ""`: the virtual CPU has no PMU, and QEMU refuses Kata's arm64 default
    `pmu=off` (`can't apply global host-arm-cpu.pmu=off: Property 'host-arm-cpu.pmu' not found`);
  - `reconnect_timeout_ms = 45000` for the Rust shim: a nested guest boots slower than its
    default wait for the in-VM agent (vsock `ECONNRESET` after ~10 s); the Go shim waits 45 s.
- `kata-deploy` (4.3.1 and 4.4.0) also creates the Cloud Hypervisor, Dragonball and OpenVMM RuntimeClasses on
  arm64, though their shims are amd64-only: a pod under one fails with
  `no runtime for "kata-clh-runtime-rs"`.

## The large KVM lane on GCE

M53's microvm class needs the whole platform: kagent and Substrate (which need the API server's
`PodCertificateRequest`, `ClusterTrustBundle` and `ClusterTrustBundleProjection` gates), the
gateway, mockllm and a Workspace, about the 19 GiB the dev kind cluster uses: more than the Lima
VM's 12 GiB beside it. `hack/lanes/gce-kvm.sh` runs the dev kind lane itself
(`hack/kind/bootstrap.sh`, unchanged) on a GCE VM with nested virtualisation, whose kind nodes then
see `/dev/kvm`, and stages Substrate's microvm class (`hack/kind/install-substrate-microvm.sh`).

```bash
CONFIRM=yes hack/lanes/gce-kvm.sh up      # VM (n2-custom-6-49152, pd-standard) + Cloud NAT + kind + platform, ~1.5 h
hack/lanes/gce-kvm.sh e2e 'M53:|M54:'     # specs inside the VM
hack/lanes/gce-kvm.sh down                # VM, disk, and the NAT once no lane VM is left
```

`hack/lanes/gce-kvm.sh kata` installs kata-deploy with every shim; `KATA_FC=1` adds Firecracker,
with a devmapper thin-pool per kind node ([sandbox classes](../guides/sandbox-classes.md)). Checked
2026-11-30 on an n2-standard-16: M58 2/2 under `kata-fc`, and its class's conformance 14/14.

Run on 2026-11-15 (x86_64, 6 vCPU, 48 GiB): the worker node advertised `ate.dev/kvm`; **M53 9/9**,
including the microvm class (a Declarative agent in a Substrate microVM, Kata on Cloud Hypervisor,
answering through the gateway), and **M54 5/5 with `E2E_LONG_EXEC=1`** (the 59-minute command in an
actor). Found on the way: the Ubuntu image needs `bzip2` (gVisor's tarball) and `docker-buildx`
(bootstrap resolves digests with `docker buildx`).

## Not run on the Lima lane

- **M53's microvm class** runs on the large lane above; on Apple silicon it would need a 20 GiB
  Lima VM with the dev kind cluster stopped.
