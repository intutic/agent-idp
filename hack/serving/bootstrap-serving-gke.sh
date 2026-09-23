#!/usr/bin/env bash
# M8b live GKE lane: real tokens from BOTH Standalone serving engines (vLLM and SGLang) on one
# NVIDIA L4, which the kind lane cannot give — SGLang publishes no arm64 CPU image, and the
# whole point of an engine choice is GPU serving.
#
# What it builds (all throwaway, all in ${ZONE}):
#   1. a zonal GKE cluster with a one-node e2-standard-2 default pool (operator, cert-manager);
#   2. a one-node SPOT g2-standard-4 + 1×L4 node pool with GKE-managed drivers — Spot because
#      the project's on-demand L4 quota is 0 everywhere and its preemptible L4 quota is 3 in
#      us-central1 only, capped by GPUS_ALL_REGIONS=1 (checked 2026-09-22): exactly one GPU;
#   3. cert-manager, our CRDs and the operator (amd64 image, pushed beforehand — see below),
#      with VLLM_STANDALONE_IMAGE pointed at vLLM's GPU build and SGLANG_STANDALONE_IMAGE at
#      SGLang's CUDA build.
#
# Then run the M8 nightly spec once per engine (they share the single GPU, so sequentially —
# the spec creates and the namespace teardown deletes the pool each time):
#
#   export KUBECONFIG=<lane kubeconfig>   # printed at the end
#   E2E_SERVING_ENGINE=vllm   E2E_SERVING_ACCELERATOR=gpu-l4 E2E_SKIP_MANAGER_BUILD=true \
#     go test -tags=e2e ./test/e2e/ -ginkgo.focus="M8:.*nightly"
#   E2E_SERVING_ENGINE=sglang E2E_SERVING_ACCELERATOR=gpu-l4 E2E_SKIP_MANAGER_BUILD=true \
#     go test -tags=e2e ./test/e2e/ -ginkgo.focus="M8:.*nightly"
#
# Prerequisites: gcloud logged in (this script never authenticates), the operator image
# cross-built and pushed: docker buildx build --platform=linux/amd64 --push -t "${IMAGE_REPO}:${IMAGE_TAG}" .
# Delete the cluster when done (hack/serving/teardown-serving-gke.sh); nothing here does that.
#
# SAFETY: every kubectl/helm call uses --kubeconfig "${LANE_KUBECONFIG}", a fresh file holding
# only this cluster. The ambient kubeconfig is never read.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
source "${ROOT_DIR}/hack/versions.env"
PROJECT="${PROJECT:?set PROJECT to the GCP project for the lane}"
ZONE="${ZONE:-us-central1-a}"
CLUSTER="${CLUSTER:-aidp-m8-l4}"
IMAGE_REPO="${IMAGE_REPO:-us-central1-docker.pkg.dev/${PROJECT}/aidp-lane/controller}"
IMAGE_TAG="${IMAGE_TAG:-m8b}"
LANE_KUBECONFIG="${LANE_KUBECONFIG:-${TMPDIR:-/tmp}/agentidp-serving-gke.kubeconfig}"
CHART_DIR="${ROOT_DIR}/charts/agent-idp"
NS=agentidp-system

log() { printf '\n==> %s\n' "$*"; }
kc() { kubectl --kubeconfig "${LANE_KUBECONFIG}" "$@"; }

log "1/5: cluster ${CLUSTER} in ${ZONE} (e2-standard-2 default pool)"
if ! gcloud container clusters describe "${CLUSTER}" --zone "${ZONE}" --project "${PROJECT}" >/dev/null 2>&1; then
  gcloud container clusters create "${CLUSTER}" --zone "${ZONE}" --project "${PROJECT}" \
    --release-channel regular --num-nodes 1 --machine-type e2-standard-2 --disk-size 50 \
    --no-enable-basic-auth --quiet
fi

log "2/5: Spot L4 node pool"
if ! gcloud container node-pools describe l4-spot --cluster "${CLUSTER}" --zone "${ZONE}" --project "${PROJECT}" >/dev/null 2>&1; then
  gcloud container node-pools create l4-spot --cluster "${CLUSTER}" --zone "${ZONE}" --project "${PROJECT}" \
    --machine-type g2-standard-4 --accelerator type=nvidia-l4,count=1,gpu-driver-version=default \
    --num-nodes 1 --spot --disk-size 100 --quiet
fi

log "3/5: kubeconfig ${LANE_KUBECONFIG}"
rm -f "${LANE_KUBECONFIG}"
KUBECONFIG="${LANE_KUBECONFIG}" gcloud container clusters get-credentials "${CLUSTER}" --zone "${ZONE}" --project "${PROJECT}" >/dev/null
kc get nodes -o wide
log "waiting for the GPU node to advertise nvidia.com/gpu"
for _ in $(seq 1 60); do
  gpus="$(kc get nodes -o jsonpath='{range .items[*]}{.status.allocatable.nvidia\.com/gpu}{"\n"}{end}' | grep -c '^[1-9]' || true)"
  [[ "${gpus}" -ge 1 ]] && break
  sleep 10
done
[[ "${gpus}" -ge 1 ]] || { echo "no node advertises nvidia.com/gpu after 10 minutes (driver install failed?)" >&2; exit 1; }

log "4/5: cert-manager ${CERT_MANAGER_VERSION}, CRDs"
kc apply -f "https://github.com/cert-manager/cert-manager/releases/download/${CERT_MANAGER_VERSION}/cert-manager.yaml"
kc -n cert-manager wait --for=condition=Available --timeout=300s deployment --all
kc apply --server-side --force-conflicts -f "${CHART_DIR}/crds/" >/dev/null

log "5/5: operator (serving profile: GPU images for both engines)"
helm upgrade --install agentidp "${CHART_DIR}" --kubeconfig "${LANE_KUBECONFIG}" \
  -n "${NS}" --create-namespace -f "${ROOT_DIR}/hack/serving/gke-serving-values.yaml" \
  --set operator.image.repository="${IMAGE_REPO}" --set operator.image.tag="${IMAGE_TAG}" \
  --set operator.env.vllmStandaloneImage="${VLLM_GPU_IMAGE}" \
  --set operator.env.sglangStandaloneImage="${SGLANG_GPU_IMAGE}" \
  --wait --timeout 10m
kc -n "${NS}" get deploy
log "serving lane ready — KUBECONFIG=${LANE_KUBECONFIG}"
