#!/usr/bin/env bash
# KubeVirt and the KubeVirt sandbox provider (providers/kubevirt), for SandboxServices on an external
# SandboxClass (docs/spec/sandbox-provider-contract.md). KubeVirt at KUBEVIRT_VERSION from its
# release manifests; where no node has /dev/kvm it runs guests by emulation (QEMU's TCG), slowly, on
# arm64 too (kind on Apple silicon, below). The provider's controller and its exec disk (the platform's sandbox-exec,
# built into a container disk) are built here and loaded into kind, or pushed to IMAGE_REGISTRY.
# Bootstrap runs it with WITH_KUBEVIRT=1, after the chart; on its own:
#
#   KUBECONFIG=<cluster> hack/kind/install-kubevirt.sh
#
#   KUBEVIRT_EMULATION=true|false  overrides the /dev/kvm check (kind: docker exec on its nodes)
#   CLASS=kubevirt-ubuntu          the SandboxClass and template it creates (empty: none)
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
source "${ROOT_DIR}/hack/versions.env"
CLUSTER_NAME="${CLUSTER_NAME:-agentidp}"
IMG_PREFIX="${IMAGE_REGISTRY:-ghcr.io/intutic}"
IMG_TAG="${IMAGE_TAG:-dev}"
CLASS="${CLASS-kubevirt-ubuntu}"
base="https://github.com/kubevirt/kubevirt/releases/download/${KUBEVIRT_VERSION}"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT

emulation="${KUBEVIRT_EMULATION:-}"
if [[ -z "${emulation}" ]]; then
  emulation=false
  if kubectl config current-context | grep -q '^kind-'; then
    for node in $(kind get nodes --name "${CLUSTER_NAME}"); do
      docker exec "${node}" test -e /dev/kvm || emulation=true
    done
  fi
fi
# KubeVirt (v1.9.1) on arm64 admits only the host-passthrough CPU model, which libvirt cannot give a
# guest without KVM (found 2026-11-16: no VM booted). There the provider gives each VMI KubeVirt's
# hook sidecar, which asks for QEMU's max model when the domain is defined (EMULATED_CPU), and
# KubeVirt runs sidecars only with its Sidecar feature gate.
emulated_cpu=false
if [[ "${emulation}" == "true" ]] && kubectl get nodes -o jsonpath='{.items[*].status.nodeInfo.architecture}' | grep -qw arm64; then
  emulated_cpu=true
fi
echo "KubeVirt ${KUBEVIRT_VERSION}, emulation=${emulation}, emulated arm64 CPU=${emulated_cpu}"
curl -fsSL --retry 5 -o "${WORK}/operator.yaml" "${base}/kubevirt-operator.yaml"
curl -fsSL --retry 5 -o "${WORK}/cr.yaml" "${base}/kubevirt-cr.yaml"
kubectl apply --server-side --force-conflicts -f "${WORK}/operator.yaml" >/dev/null
kubectl -n kubevirt rollout status deployment virt-operator --timeout=600s
kubectl apply --server-side --force-conflicts -f "${WORK}/cr.yaml" >/dev/null
gates='[]'
[[ "${emulated_cpu}" == "true" ]] && gates='["Sidecar"]'
kubectl -n kubevirt patch kubevirt kubevirt --type merge \
  -p "{\"spec\":{\"configuration\":{\"developerConfiguration\":{\"useEmulation\":${emulation},\"featureGates\":${gates}}}}}" >/dev/null
kubectl -n kubevirt wait kubevirt kubevirt --for condition=Available --timeout=1200s

echo "KubeVirt sandbox provider ${IMG_PREFIX}/kubevirt-sandbox-provider:${IMG_TAG}"
provider="${IMG_PREFIX}/kubevirt-sandbox-provider:${IMG_TAG}"
disk="${IMG_PREFIX}/kubevirt-exec-disk:${IMG_TAG}"
if [[ -n "${IMAGE_REGISTRY:-}" ]]; then
  docker buildx build --platform=linux/amd64 --provenance=false --push -t "${provider}" "${ROOT_DIR}/providers/kubevirt"
  docker buildx build --platform=linux/amd64 --provenance=false --push -t "${disk}" \
    --build-arg "EXEC_IMAGE=${IMG_PREFIX}/sandbox-exec:${IMG_TAG}" -f "${ROOT_DIR}/providers/kubevirt/Dockerfile.exec-disk" "${ROOT_DIR}/providers/kubevirt"
else
  docker build --provenance=false -t "${provider}" "${ROOT_DIR}/providers/kubevirt"
  docker build --provenance=false -t "${disk}" --build-arg "EXEC_IMAGE=${IMG_PREFIX}/sandbox-exec:${IMG_TAG}" \
    -f "${ROOT_DIR}/providers/kubevirt/Dockerfile.exec-disk" "${ROOT_DIR}/providers/kubevirt"
  kind load docker-image "${provider}" "${disk}" --name "${CLUSTER_NAME}"
fi
"${ROOT_DIR}/providers/kubevirt/bin/kustomize" version >/dev/null 2>&1 || make -C "${ROOT_DIR}/providers/kubevirt" kustomize >/dev/null
"${ROOT_DIR}/providers/kubevirt/bin/kustomize" build "${ROOT_DIR}/providers/kubevirt/config/default" > "${WORK}/provider.yaml"
python3 - "${WORK}/provider.yaml" "${provider}" "${disk}" "${emulated_cpu}" <<'PY'
import sys
import yaml
path, provider, disk, emulated_cpu = sys.argv[1:]
docs = [d for d in yaml.safe_load_all(open(path)) if d]
for d in docs:
    if d.get("kind") == "Deployment":
        for c in d["spec"]["template"]["spec"]["containers"]:
            if c["name"] == "manager":
                c["image"] = provider
                c["imagePullPolicy"] = "IfNotPresent"
                c["env"] = [e if e["name"] != "EXEC_DISK_IMAGE" else {"name": "EXEC_DISK_IMAGE", "value": disk} for e in c.get("env", [])]
                c["env"].append({"name": "EMULATED_CPU", "value": emulated_cpu})
yaml.safe_dump_all(docs, open(path, "w"), sort_keys=False)
PY
kubectl apply --server-side --force-conflicts -f "${WORK}/provider.yaml" >/dev/null
kubectl -n kubevirt-sandbox-provider-system rollout restart deployment kubevirt-sandbox-provider-controller-manager >/dev/null
kubectl -n kubevirt-sandbox-provider-system rollout status deployment kubevirt-sandbox-provider-controller-manager --timeout=300s

if [[ -n "${CLASS}" ]]; then
  kubectl apply -f - >/dev/null <<YAML
apiVersion: kubevirt.sandbox.agentidp.io/v1alpha1
kind: KubeVirtSandboxTemplate
metadata: {name: ${CLASS}}
spec:
  template:
    spec: {containerDisk: ${KUBEVIRT_CONTAINER_DISK}, cpu: 1, memory: 1Gi}
---
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxClass
metadata: {name: ${CLASS}}
spec:
  provider: external
  isolation: Sandboxed
  external:
    controllerName: kubevirt.sandbox.agentidp.io
    templateRef: {apiGroup: kubevirt.sandbox.agentidp.io, kind: KubeVirtSandboxTemplate, name: ${CLASS}}
YAML
  kubectl wait --for=condition=Ready "sandboxclass/${CLASS}" --timeout=300s
fi
kubectl get sandboxclasses
