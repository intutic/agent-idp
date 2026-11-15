#!/usr/bin/env bash
# AIBrix's ModelAdapter and PodAutoscaler controllers, for ModelPools on an aibrix ServingClass
# (docs/guides/serving-classes.md). Only those two of AIBrix's standalone bundles, at
# AIBRIX_VERSION; never its dependency bundle (it would replace this cluster's Gateway API and Ray
# CRDs) nor its gateway. Run by bootstrap with WITH_AIBRIX=1; on its own:
#
#   KUBECONFIG=<cluster> hack/kind/install-aibrix.sh
#
# What it changes from AIBrix's bundles:
# - the adapter controller runs with --enable-runtime-sidecar: the platform puts AIBrix's runtime
#   beside vLLM to download s3:// adapters (AIBrix's direct path takes only huggingface:// URLs);
# - no AIBrix webhook, and the adapter controller runs with --disable-webhook: the adapter bundle's
#   webhooks act on every Deployment and Pod (sidecar injection, which the platform does itself),
#   and with webhooks on, its v0.8.0 controller registers one per AIBrix kind and fails on KVCache,
#   whose type it never registered. The operator writes complete ModelAdapters, so their defaulting
#   webhook has nothing to add;
# - requests are lowered for kind.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
source "${ROOT_DIR}/hack/versions.env"
NS=aibrix-system
base="github.com/vllm-project/aibrix/config/standalone"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT

kubectl get ns "${NS}" >/dev/null 2>&1 || kubectl create ns "${NS}" >/dev/null
for bundle in model-adapter-controller autoscaler-controller; do
  kubectl kustomize "${base}/${bundle}?ref=${AIBRIX_VERSION}" > "${WORK}/${bundle}.yaml"
done
python3 "${ROOT_DIR}/hack/kind/aibrix-filter.py" "${WORK}"

# Webhook configurations an earlier install left.
for wh in aibrix-mutating-webhook-configuration aibrix-lora-mutating-webhook-configuration; do
  kubectl delete mutatingwebhookconfiguration "${wh}" --ignore-not-found >/dev/null
done
for wh in aibrix-validating-webhook-configuration aibrix-lora-validating-webhook-configuration; do
  kubectl delete validatingwebhookconfiguration "${wh}" --ignore-not-found >/dev/null
done
kubectl apply --server-side --force-conflicts -f "${WORK}/aibrix.yaml" >/dev/null
kubectl -n "${NS}" rollout status deployment aibrix-lora-controller-manager --timeout=600s
kubectl -n "${NS}" wait --for=condition=Available --timeout=600s deployment --all
kubectl -n "${NS}" get deployment
