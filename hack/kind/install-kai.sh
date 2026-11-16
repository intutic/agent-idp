#!/usr/bin/env bash
# KAI Scheduler for serving pods (M66, docs/guides/serving-schedulers.md): KAI at KAI_VERSION from its
# Helm chart, and KubeRay switched to it (batchScheduler.name=kai-scheduler), since KubeRay runs one
# batch scheduler per install. Bootstrap runs it with WITH_KAI=1, before the chart, whose
# kai.enabled Queues need KAI's CRDs. On a cluster that already runs the platform:
#
#   KUBECONFIG=<cluster> hack/kind/install-kai.sh
#   helm upgrade agentidp charts/agent-idp -n agentidp-system --reuse-values \
#     --set kai.enabled=true --set volcano.enabled=false \
#     --set kai.parentQueue=agentidp --set kai.queueName=agentidp-serving
#
# Back to Volcano: KUBERAY_BATCH_SCHEDULER=volcano hack/kind/install-kai.sh switches KubeRay only;
# then the same helm upgrade with kai.enabled=false and volcano.enabled=true.
#
# KAI's pod webhooks run only for pods with schedulerName kai-scheduler (their match condition),
# so a stopped KAI never blocks other pods.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
source "${ROOT_DIR}/hack/versions.env"
KUBERAY_BATCH_SCHEDULER="${KUBERAY_BATCH_SCHEDULER:-kai-scheduler}"

if [[ "${KUBERAY_BATCH_SCHEDULER}" == "kai-scheduler" ]]; then
  echo "KAI Scheduler ${KAI_VERSION}"
  helm upgrade -i kai-scheduler oci://ghcr.io/kai-scheduler/kai-scheduler/kai-scheduler \
    --version "${KAI_VERSION}" -n kai-scheduler --create-namespace --wait --timeout 10m >/dev/null
  # KAI's operator creates its components after the chart: wait for them, the scheduler last.
  for _ in $(seq 60); do
    kubectl -n kai-scheduler get deployment kai-scheduler-default >/dev/null 2>&1 && break
    sleep 5
  done
  kubectl -n kai-scheduler wait --for=condition=Available deployment --all --timeout=600s
fi

echo "KubeRay ${KUBERAY_OPERATOR_VERSION}: batchScheduler.name=${KUBERAY_BATCH_SCHEDULER}"
helm repo add kuberay https://ray-project.github.io/kuberay-helm/ >/dev/null 2>&1 || true
helm repo update kuberay >/dev/null
helm upgrade --install kuberay-operator kuberay/kuberay-operator --version "${KUBERAY_OPERATOR_VERSION}" \
  -n kuberay-system --create-namespace --reuse-values --set "batchScheduler.name=${KUBERAY_BATCH_SCHEDULER}" \
  --wait --timeout 5m >/dev/null
kubectl -n kuberay-system rollout status deployment/kuberay-operator --timeout=300s
