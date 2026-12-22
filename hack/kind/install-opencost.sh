#!/usr/bin/env bash
# OpenCost, the cost source of the efficiency reports: what each pod costs, from the lane's
# Prometheus (release prometheus in monitoring) and fixed prices, since a kind node has none:
# CPU $0.05 per core-hour, memory $0.01 per GiB-hour, GPU $1.00 per GPU-hour. Bootstrap runs it
# with WITH_OPENCOST=1. On a cluster that already runs that Prometheus:
#
#   KUBECONFIG=<cluster> hack/kind/install-opencost.sh
#
# Its API has no authentication and shows every namespace's cost, so it stays inside the cluster: a
# ClusterIP Service, no UI, no MCP server, no Ingress.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
source "${ROOT_DIR}/hack/versions.env"

helm repo add opencost https://opencost.github.io/opencost-helm-chart >/dev/null 2>&1 || true
helm repo update opencost >/dev/null
helm upgrade --install opencost opencost/opencost --version "${OPENCOST_CHART_VERSION}" \
  -n opencost --create-namespace --wait --timeout 5m -f - <<'YAML'
service:
  type: ClusterIP
# Its own metrics hold the node prices and, without kube-state-metrics on this lane, the pods'
# requests: the chart's kubernetes-pods job of the lane's Prometheus scrapes them.
podAnnotations:
  prometheus.io/scrape: "true"
  prometheus.io/port: "9003"
opencost:
  exporter:
    prometheusDataSource:
      # The default, one sample in five minutes, misses the end-to-end specs' windows of a few.
      queryResolutionSeconds: 60
  ui:
    enabled: false
  mcp:
    enabled: false
  prometheus:
    internal:
      serviceName: prometheus-server
      namespaceName: monitoring
      port: 80
  customPricing:
    enabled: true
    costModel:
      description: Fixed prices of the kind lane
      CPU: "0.05"
      spotCPU: "0.05"
      RAM: "0.01"
      spotRAM: "0.01"
      GPU: "1.00"
      storage: "0"
YAML
# The chart lets its only replica be unavailable, so --wait does not wait for it.
kubectl -n opencost rollout status deployment/opencost --timeout=5m
