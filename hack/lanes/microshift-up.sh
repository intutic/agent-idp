#!/usr/bin/env bash
# The MicroShift lane (provider-hub part 2, slice 14): a Lima VM running the community MicroShift
# build, so the chart can be checked against OpenShift's APIs (SCCs, Routes, openshift-dns,
# CRI-O) without OKD. Writes the lane's kubeconfig to $MICROSHIFT_KUBECONFIG (default
# /tmp/agentidp-microshift-kubeconfig.yaml). Stop it with hack/lanes/microshift-down.sh.
set -euo pipefail
cd "$(dirname "$0")/../.."
VM="${MICROSHIFT_VM:-agentidp-microshift}"
KUBECONFIG_OUT="${MICROSHIFT_KUBECONFIG:-/tmp/agentidp-microshift-kubeconfig.yaml}"
MICROSHIFT_RELEASE="${MICROSHIFT_RELEASE:-4.22.0_202610071017_g0a516b4eb_4.22.0_okd_scos.ec.16}"

command -v limactl >/dev/null || { echo "install Lima first: brew install lima" >&2; exit 1; }
if ! limactl list -q 2>/dev/null | grep -qx "${VM}"; then
  limactl create --name "${VM}" --tty=false hack/lanes/lima-microshift.yaml
fi
limactl start "${VM}" --tty=false

limactl shell "${VM}" -- sudo env MS_REL="${MICROSHIFT_RELEASE}" bash -ec '
if ! systemctl is-active --quiet microshift; then
  arch=$(uname -m)
  base="https://github.com/microshift-io/microshift/releases/download/${MS_REL}"
  src="https://raw.githubusercontent.com/microshift-io/microshift/${MS_REL}/src/deb/install.sh"
  rm -rf /tmp/microshift-debs && mkdir -p /tmp/microshift-debs
  curl -fsSL --retry 4 "${base}/microshift-debs-${arch}.tgz" | tar -xz -C /tmp/microshift-debs
  curl -fsSL --retry 4 -o /tmp/microshift-install.sh "${src}"
  debdir=$(dirname "$(find /tmp/microshift-debs -name "microshift_*.deb" | head -1)")
  bash /tmp/microshift-install.sh "${debdir}"
fi
for _ in $(seq 1 60); do test -f /var/lib/microshift/resources/kubeadmin/kubeconfig && break; sleep 5; done
'
limactl shell "${VM}" -- sudo cat /var/lib/microshift/resources/kubeadmin/kubeconfig > "${KUBECONFIG_OUT}"
chmod 600 "${KUBECONFIG_OUT}"
# This kubeconfig names https://localhost:6443 (a certificate MicroShift signs for localhost), which
# Lima forwards from the guest.
export KUBECONFIG="${KUBECONFIG_OUT}"
for _ in $(seq 1 60); do kubectl get --raw /readyz >/dev/null 2>&1 && break; sleep 5; done
kubectl api-resources --api-group=security.openshift.io -o name
kubectl api-resources --api-group=route.openshift.io -o name

if [ "${MICROSHIFT_PLATFORM:-1}" = "1" ]; then
  # shellcheck source=/dev/null
  . hack/versions.env
  kubectl apply -f "https://github.com/cert-manager/cert-manager/releases/download/${CERT_MANAGER_VERSION}/cert-manager.yaml" >/dev/null
  kubectl -n cert-manager wait --for=condition=Available --timeout=300s deployment --all
  kubectl apply -f "https://github.com/kubernetes-sigs/agent-sandbox/releases/download/${AGENT_SANDBOX_VERSION}/sandbox-with-extensions.yaml" >/dev/null
  kubectl -n agent-sandbox-system wait --for=condition=Available --timeout=300s deployment --all
  # The platform's images, from the dev kind cluster's node, into CRI-O's storage (root podman
  # shares it).
  limactl shell "${VM}" -- sh -c 'command -v podman >/dev/null || sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -q podman >/dev/null'
  KIND_NODE="${KIND_NODE:-agentidp-worker}"
  for img in controller sandbox-exec sandbox-server; do
    ref="ghcr.io/intutic/${img}:dev"
    docker exec "${KIND_NODE}" ctr -n k8s.io images export --platform linux/arm64 - "${ref}" \
      | limactl shell "${VM}" -- sudo podman load >/dev/null
    echo "loaded ${ref}"
  done
  kubectl apply --server-side --force-conflicts -f charts/agent-idp/crds/ >/dev/null
  cidrs=$(kubectl -n default get endpointslice -l kubernetes.io/service-name=kubernetes \
    -o jsonpath='{range .items[*].endpoints[*]}{.addresses[0]}{"/32,"}{end}')
  helm upgrade --install agentidp charts/agent-idp -n agentidp-system --create-namespace \
    -f hack/lanes/microshift-values.yaml --set-string "networkPolicy.apiServerEgress.cidrs={${cidrs%,}}" \
    --wait --timeout 10m
fi
echo "MicroShift lane up: KUBECONFIG=${KUBECONFIG_OUT}"
