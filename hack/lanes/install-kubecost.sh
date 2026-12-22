#!/usr/bin/env bash
# Kubecost on a lane, to check that the efficiency reports read their prices from it (story 4.3).
# The platform never installs Kubecost: it is commercial, and an admin who runs one points
# operator.env.costProvider and costAddress at it (docs/guides/efficiency.md).
#
#   KUBECONFIG=<cluster> hack/lanes/install-kubecost.sh            install
#   KUBECONFIG=<cluster> hack/lanes/install-kubecost.sh uninstall  remove it, its volumes included
#
# The API has no authentication and shows every namespace's cost, so it stays inside the cluster.
# Off: telemetry, which the chart sends by default; the cluster controller, whose Actions resize and
# remove workloads the operator owns; and what prices no pod.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
source "${ROOT_DIR}/hack/versions.env"

if [[ "${1:-}" == "uninstall" ]]; then
  helm uninstall kubecost -n kubecost --ignore-not-found --wait
  # The chart keeps its volumes (helm.sh/resource-policy: keep); the namespace takes them along.
  kubectl delete namespace kubecost --ignore-not-found --timeout=5m
  kubectl delete crd turndownschedules.kubecost.com --ignore-not-found # Helm keeps a chart's CRDs
  exit 0
fi

helm upgrade --install kubecost kubecost --repo https://kubecost.github.io/kubecost/ \
  --version "${KUBECOST_CHART_VERSION}" -n kubecost --create-namespace --wait --timeout 15m -f - <<'YAML'
global:
  clusterId: lane
telemetry: {enabled: false}
clusterController: {enabled: false}
kubecostProductConfigs:
  actions: {enabled: false}
networkCosts: {enabled: false}
forecasting: {enabled: false}
cloudCost: {enabled: false}
diagnostics: {enabled: false}
heartbeat: {enabled: false}
reporting: {logCollection: false}
mcp: {enabled: false}
localStore:
  persistentVolume: {size: 4Gi}
aggregator:
  aggregatorDbStorage: {storageRequest: 4Gi} # the chart asks for 128Gi
finopsagent:
  agent:
    kubecost:
      # The prices of hack/kind/install-opencost.sh, by the hour: a kind node has none.
      customPrices: {enabled: true, CPU: "0.05", spotCPU: "0.05", RAM: "0.01", spotRAM: "0.01", GPU: "1.00", spotGPU: "1.00", storage: "0"}
YAML
