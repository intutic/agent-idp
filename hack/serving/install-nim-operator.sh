#!/usr/bin/env bash
# NVIDIA's NIM Operator at NIM_OPERATOR_VERSION (M67, docs/guides/serving-classes.md), for a nim
# ServingClass: its Helm chart from NGC's repository, into namespace nim-operator. Nodes need
# nvidia.com/gpu (GKE's managed drivers, or the GPU Operator). The bootstrap of the GKE serving lane
# runs it with WITH_NIM=1; on its own:
#
#   KUBECONFIG=<cluster> hack/serving/install-nim-operator.sh
#
# NIM images and the NGC key are never handled here: a pool's namespace holds the Secrets its owner
# creates (the guide's NIM section).
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
source "${ROOT_DIR}/hack/versions.env"
helm repo add nvidia https://helm.ngc.nvidia.com/nvidia >/dev/null 2>&1 || true
helm repo update nvidia >/dev/null
kubectl create namespace nim-operator --dry-run=client -o yaml | kubectl apply -f - >/dev/null
helm upgrade --install nim-operator nvidia/k8s-nim-operator --version "${NIM_OPERATOR_VERSION}" \
  -n nim-operator --wait --timeout 10m >/dev/null
kubectl -n nim-operator wait --for=condition=Available deployment --all --timeout=300s
kubectl get crd nimservices.apps.nvidia.com -o name
kubectl -n nim-operator get deployments -o name
