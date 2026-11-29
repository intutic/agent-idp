# KubeVirt sandbox provider

Runs the sandboxes of an Agent-IDP `SandboxService` as KubeVirt virtual machines, on the
[Sandbox Provider Contract](../../docs/spec/sandbox-provider-contract.md). It is the first
provider outside the core: its own Go module and kubebuilder project; the platform imports
nothing of it, and it imports nothing of the platform.

```yaml
apiVersion: kubevirt.sandbox.agentidp.io/v1alpha1
kind: KubeVirtSandboxTemplate
metadata: {name: ubuntu}
spec:
  template:
    spec: {containerDisk: quay.io/containerdisks/ubuntu:24.04, cpu: 1, memory: 1Gi}
---
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxClass
metadata: {name: kubevirt-ubuntu}
spec:
  provider: external
  isolation: Sandboxed
  external:
    controllerName: kubevirt.sandbox.agentidp.io
    templateRef: {apiGroup: kubevirt.sandbox.agentidp.io, kind: KubeVirtSandboxTemplate, name: ubuntu}
```

A Native `SandboxService` naming `kubevirt-ubuntu` then gets one VM per sandbox.

## How a sandbox runs

For each `KubeVirtSandbox` the platform's sandbox server creates, the controller makes a
`VirtualMachineInstance` of the same name (owned by it, so it goes with it):

- **Disks:** the template's container disk; the exec disk (`EXEC_DISK_IMAGE`, `Dockerfile.exec-disk`),
  an ISO labelled `AGENTIDP` carrying the platform's `sandbox-exec`, built from its exec image; and a
  cloud-init disk from a Secret the controller writes (`<sandbox>-cloudinit`, owned likewise).
- **Cloud-init** writes the daemon's token, installs `sandbox-exec` from the exec disk and starts it
  under systemd on port 9000. A NonRoot sandbox's commands run as uid 1000 (`useradd`'d); a Root
  one's as root. `spec.sandbox.env` is set for every command. The guest needs cloud-init and
  systemd; the platform's conformance suite also needs `sh` and `python3`.
- **Network:** masquerade on the pod network, so the guest is reached at the virt-launcher pod's
  IP. The pod carries `spec.sandbox.podLabels`, so the service's NetworkPolicies govern it: only the
  service's server reaches the daemon, and the sandbox's egress is the service's.
- **Ready** once the VMI is Running with an address on the pod network; `status.address` is then
  `<pod IP>:9000`. The VMI has no readiness probe: it would come from the node, and the service's
  NetworkPolicy admits only the service's server to port 9000, so a CNI applying the policy to host
  traffic would keep the VMI from ever being Ready. The platform's server waits for the daemon to
  accept a connection itself, as the contract says. A VMI that stops reports `status.failureMessage`.
- **Sizing:** the template's `cpu` and `memory`, or `spec.sandbox.resources.limits` when set (a
  fractional CPU rounds up to a core).
- **Refused:** a caller's `image` (a VM boots its template's disk), as `status.failureMessage`.

The provider does not use `spec.sandbox.execImage`: a container disk cannot be made from it at
run time, so the exec disk is built with the provider, from the platform's exec image of the same
release.

## RBAC

`config/rbac/agentidp_operator_role.yaml` is labelled `sandbox.agentidp.io/aggregate-to-operator`,
which the platform's `agentidp-sandbox-providers` ClusterRole aggregates: the operator reads
templates and grants each service's server a Role on `kubevirtsandboxes`. The controller itself may
read sandboxes, write their status, create and delete VMIs, and write Secrets.

## Install

`hack/kind/install-kubevirt.sh` at the repository root (bootstrap's `WITH_KUBEVIRT=1`) installs
KubeVirt at `KUBEVIRT_VERSION`, builds this provider and its exec disk, deploys them, and creates
the `kubevirt-ubuntu` class. Where no node has `/dev/kvm`, KubeVirt runs guests by emulation
(`useEmulation`, QEMU's TCG), a boot taking minutes. On arm64 that needs one more step: KubeVirt
v1.9.1 admits only the `host-passthrough` CPU model there, which libvirt cannot give without KVM
("unsupported configuration: CPU mode 'host-passthrough' for aarch64 qemu domain on aarch64 host").
So where KubeVirt emulates arm64 guests, the installer turns on KubeVirt's `Sidecar` feature gate and
the provider's `EMULATED_CPU`: each VMI then carries KubeVirt's hook sidecar
(`hooks.kubevirt.io/hookSidecars`), whose script, in a ConfigMap `<sandbox>-cpu-hook` beside it,
turns the domain's CPU into QEMU's `max` model when libvirt defines it. Checked on kind on Apple
silicon (Docker Desktop, 2026-11-29): an Ubuntu 24.04 guest boots and answers. With KVM, use
`hack/lanes/gce-kvm.sh up`, then `hack/lanes/gce-kvm.sh kubevirt`.

## Tests

- `make test`: unit tests (cloud-init, the VMI, status) and envtest with a stand-in VMI CRD
  (`test/crds`). The repository's `make test` runs it.
- M64 (`test/e2e/m64_kubevirt_test.go`): the platform's conformance suite on `kubevirt-ubuntu`
  (`make sandbox-conformance CLASS=kubevirt-ubuntu`), with KVM; by emulation only with
  `E2E_KUBEVIRT_EMULATION=1`. Its report is `docs/conformance/sandbox/kubevirt-ubuntu.yaml`.
