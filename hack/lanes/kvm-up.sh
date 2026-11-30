#!/usr/bin/env bash
# The KVM lane (provider-hub part 2, slice 13): a Lima VM with nested virtualization running k3s,
# with Kata Containers from kata-deploy, for the specs kind cannot run (M58 Kata, M53's microvm
# class). Writes the lane's kubeconfig to $KVM_KUBECONFIG (default /tmp/agentidp-kvm-kubeconfig.yaml).
#
# Usage: hack/lanes/kvm-up.sh            (then hack/lanes/kvm-down.sh)
set -euo pipefail
cd "$(dirname "$0")/../.."
VM="${KVM_VM:-agentidp-kvm}"
KUBECONFIG_OUT="${KVM_KUBECONFIG:-/tmp/agentidp-kvm-kubeconfig.yaml}"
# shellcheck source=/dev/null
. hack/versions.env

command -v limactl >/dev/null || { echo "install Lima first: brew install lima" >&2; exit 1; }
if ! limactl list -q 2>/dev/null | grep -qx "${VM}"; then
  limactl create --name "${VM}" --tty=false hack/lanes/lima-kvm.yaml
fi
limactl start "${VM}" --tty=false
limactl shell "${VM}" -- test -c /dev/kvm || { echo "the VM has no /dev/kvm: nested virtualization needs Apple M3 or later and macOS 15 or later" >&2; exit 1; }

# k3s listens on the guest's 6443, which Lima forwards to the host's localhost.
limactl shell "${VM}" -- sudo cat /etc/rancher/k3s/k3s.yaml > "${KUBECONFIG_OUT}"
chmod 600 "${KUBECONFIG_OUT}"
export KUBECONFIG="${KUBECONFIG_OUT}"
[ "$(kubectl config current-context)" = "default" ] || { echo "unexpected context in ${KUBECONFIG_OUT}" >&2; exit 1; }
kubectl wait --for=condition=Ready node --all --timeout=300s

# kata-deploy, pinned. arm64 gets only the QEMU shims from the chart's defaults.
helm upgrade --install kata-deploy oci://ghcr.io/kata-containers/kata-deploy-charts/kata-deploy \
  --version "${KATA_VERSION}" --namespace kube-system --set k8sDistribution=k3s --wait --timeout 15m
kubectl wait --for=jsonpath='{.metadata.labels.katacontainers\.io/kata-runtime}'=true node --all --timeout=600s

# Apple silicon's nested virtualization (checked on an M4 Pro, macOS 27, 2026-11-15) needs two
# changes to kata-deploy's QEMU shims, as config.d drop-ins:
# - it exposes no PMU, so QEMU refuses Kata's arm64 default cpu_features "pmu=off"
#   ("can't apply global host-arm-cpu.pmu=off: Property 'host-arm-cpu.pmu' not found");
# - a guest boots slower nested, and the Rust shim stops waiting for its agent after ~10 s
#   (vsock ECONNRESET), where the Go shim waits 45.
# kata-deploy's Cloud Hypervisor, Dragonball and OpenVMM RuntimeClasses exist on arm64 too, but
# their shims are amd64-only: "no runtime for kata-clh-runtime-rs".
limactl shell "${VM}" -- sudo sh -ec '
for d in /opt/kata/share/defaults/kata-containers/runtimes/qemu \
         /opt/kata/share/defaults/kata-containers/runtime-rs/runtimes/qemu-runtime-rs; do
  mkdir -p "$d/config.d"
  printf "[hypervisor.qemu]\ncpu_features = \"\"\n" > "$d/config.d/50-apple-nested.toml"
done
printf "\n[agent.kata]\nreconnect_timeout_ms = 45000\n" \
  >> /opt/kata/share/defaults/kata-containers/runtime-rs/runtimes/qemu-runtime-rs/config.d/50-apple-nested.toml'
kubectl get runtimeclass

if [ "${KVM_PLATFORM:-1}" = "1" ]; then
  # shellcheck source=/dev/null
  . hack/versions.env
  kubectl apply -f "https://github.com/cert-manager/cert-manager/releases/download/${CERT_MANAGER_VERSION}/cert-manager.yaml" >/dev/null
  kubectl -n cert-manager wait --for=condition=Available --timeout=300s deployment --all
  kubectl apply -f "https://github.com/kubernetes-sigs/agent-sandbox/releases/download/${AGENT_SANDBOX_VERSION}/sandbox-with-extensions.yaml" >/dev/null
  kubectl -n agent-sandbox-system wait --for=condition=Available --timeout=300s deployment --all
  # The platform's images, from the dev kind cluster's node (both arm64; they are built there by
  # hack/kind/bootstrap.sh and never pushed).
  KIND_NODE="${KIND_NODE:-agentidp-worker}"
  for img in controller guardian harness-echo sandbox-exec sandbox-server; do
    ref="ghcr.io/intutic/${img}:dev"
    docker exec "${KIND_NODE}" ctr -n k8s.io images export --platform linux/arm64 - "${ref}" \
      | limactl shell "${VM}" -- sudo k3s ctr -n k8s.io images import - >/dev/null
    echo "imported ${ref}"
  done
  kubectl apply --server-side --force-conflicts -f charts/agent-idp/crds/ >/dev/null
  helm upgrade --install agentidp charts/agent-idp -n agentidp-system --create-namespace \
    -f hack/lanes/kvm-values.yaml --wait --timeout 10m
fi
echo "KVM lane up: KUBECONFIG=${KUBECONFIG_OUT}"
