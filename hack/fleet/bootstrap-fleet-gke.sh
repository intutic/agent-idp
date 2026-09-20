#!/usr/bin/env bash
# M23 live GKE lane: the same fleet the kind lane builds, across three real GKE clusters in
# three regions (hub us-west1, spokes europe-west1 / us-east1). Proves what kind cannot: the
# klusterlet reaching a hub over the public internet, and placement across real regions.
#
# Prerequisites, because this lane costs real money and cannot build its own inputs:
#   1. three GKE clusters already created (one node each is enough; the lane was verified on
#      e2-standard-2, which is 2 vCPU — GKE's own system pods leave ~1.2 of them);
#   2. the operator image cross-built for linux/amd64 and pushed where those clusters can pull
#      it, e.g. docker buildx build --platform=linux/amd64 --push -t "${IMAGE_REPO}:${IMAGE_TAG}" .
# Override PROJECT / IMAGE_REPO / IMAGE_TAG / HUB / SPOKES from the environment to run it
# somewhere else. Delete the clusters when the gate has run; nothing here does that for you.
#
# SAFETY: every call passes --kubeconfig "${FLEET_KUBECONFIG}" and an explicit context, and the
# kubeconfig is built from scratch in a temp file holding only this lane's three clusters. The
# ambient kubeconfig is never read, so an unrelated cluster can never be a target here.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
source "${ROOT_DIR}/hack/versions.env"
PROJECT="${PROJECT:?set PROJECT to the GCP project holding the lane clusters}"
IMAGE_REPO="${IMAGE_REPO:-us-central1-docker.pkg.dev/${PROJECT}/aidp-lane/controller}"
IMAGE_TAG="${IMAGE_TAG:-m23}"
FLEET_KUBECONFIG="${FLEET_KUBECONFIG:-${TMPDIR:-/tmp}/agentidp-fleet-gke.kubeconfig}"
CLUSTERADM="${ROOT_DIR}/bin/clusteradm"
CHART_DIR="${ROOT_DIR}/charts/agent-idp"
NS=agentidp-system
CLUSTER_SET=agentidp-fleet
# gke cluster:zone:ManagedCluster name:jurisdiction:region
HUB="${HUB:-aidp-m23-hub:us-west1-b}"
SPOKES=("aidp-m23-eu:europe-west1-b:agentidp-spoke-eu:EU:eu-west" "aidp-m23-us:us-east1-b:agentidp-spoke-us:US:us-east")
HUB_CONTEXT=gke-agentidp-hub

log() { printf '\n==> %s\n' "$*"; }
hubctl() { kubectl --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}" "$@"; }

creds() { # cluster zone context
  KUBECONFIG="${FLEET_KUBECONFIG}" gcloud container clusters get-credentials "$1" --zone "$2" --project "${PROJECT}" >/dev/null 2>&1
  local raw="gke_${PROJECT}_$2_$1"
  KUBECONFIG="${FLEET_KUBECONFIG}" kubectl config delete-context "$3" >/dev/null 2>&1 || true
  KUBECONFIG="${FLEET_KUBECONFIG}" kubectl config rename-context "${raw}" "$3" >/dev/null
}

log "1/5: kubeconfig (${FLEET_KUBECONFIG})"
rm -f "${FLEET_KUBECONFIG}"
IFS=: read -r hub_name hub_zone <<<"${HUB}"
creds "${hub_name}" "${hub_zone}" "${HUB_CONTEXT}"
for s in "${SPOKES[@]}"; do
  IFS=: read -r name zone mc _ _ <<<"${s}"
  creds "${name}" "${zone}" "gke-${mc}"
done
KUBECONFIG="${FLEET_KUBECONFIG}" kubectl config use-context "${HUB_CONTEXT}" >/dev/null

log "2/5: hub ${hub_name}: cert-manager ${CERT_MANAGER_VERSION}, CRDs, operator"
hubctl apply -f "https://github.com/cert-manager/cert-manager/releases/download/${CERT_MANAGER_VERSION}/cert-manager.yaml"
hubctl -n cert-manager wait --for=condition=Available --timeout=300s deployment --all
hubctl apply --server-side --force-conflicts -f "${CHART_DIR}/crds/" >/dev/null
helm upgrade --install agentidp "${CHART_DIR}" --kubeconfig "${FLEET_KUBECONFIG}" --kube-context "${HUB_CONTEXT}" \
  -n "${NS}" --create-namespace -f "${ROOT_DIR}/hack/fleet/gke-hub-values.yaml" \
  --set operator.image.repository="${IMAGE_REPO}" --set operator.image.tag="${IMAGE_TAG}" \
  --wait --timeout 10m

log "3/5: OCM cluster manager ${OCM_VERSION} on the hub"
hubctl get clustermanager cluster-manager >/dev/null 2>&1 || \
  "${CLUSTERADM}" init --wait --bundle-version "${OCM_VERSION}" --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}"
HUB_TOKEN="$("${CLUSTERADM}" get token --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}" -o json \
  | python3 -c 'import json,sys; print(json.load(sys.stdin)["hub-token"])')"
HUB_APISERVER="$(hubctl config view --minify -o jsonpath='{.clusters[0].cluster.server}')"
echo "hub apiserver: ${HUB_APISERVER}"

log "4/5: spokes"
for s in "${SPOKES[@]}"; do
  IFS=: read -r name zone mc jurisdiction region <<<"${s}"
  ctx="gke-${mc}"
  spokectl() { kubectl --kubeconfig "${FLEET_KUBECONFIG}" --context "${ctx}" "$@"; }

  log "${mc} (${name}, ${zone}): operator, spoke profile"
  spokectl apply --server-side --force-conflicts -f "${CHART_DIR}/crds/" >/dev/null
  helm upgrade --install agentidp "${CHART_DIR}" --kubeconfig "${FLEET_KUBECONFIG}" --kube-context "${ctx}" \
    -n "${NS}" --create-namespace -f "${ROOT_DIR}/hack/fleet/spoke-values.yaml" \
    --set operator.image.repository="${IMAGE_REPO}" --set operator.image.tag="${IMAGE_TAG}" \
    --wait --timeout 10m

  log "${mc}: join the hub over the public internet"
  if ! hubctl get managedcluster "${mc}" >/dev/null 2>&1; then
    "${CLUSTERADM}" join --hub-token "${HUB_TOKEN}" --hub-apiserver "${HUB_APISERVER}" \
      --cluster-name "${mc}" --bundle-version "${OCM_VERSION}" --wait \
      --kubeconfig "${FLEET_KUBECONFIG}" --context "${ctx}"
  fi
  "${CLUSTERADM}" accept --clusters "${mc}" --wait --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}"

  log "${mc}: ClusterClaims ${jurisdiction}/${region}"
  spokectl wait --for=condition=Established crd/clusterclaims.cluster.open-cluster-management.io --timeout=180s
  cat <<EOF | spokectl apply -f -
apiVersion: cluster.open-cluster-management.io/v1alpha1
kind: ClusterClaim
metadata:
  name: jurisdiction.agentidp.io
spec:
  value: ${jurisdiction}
---
apiVersion: cluster.open-cluster-management.io/v1alpha1
kind: ClusterClaim
metadata:
  name: region.agentidp.io
spec:
  value: ${region}
EOF
done

log "5/5: ClusterSet ${CLUSTER_SET} + claim sync"
names="$(printf '%s\n' "${SPOKES[@]}" | cut -d: -f3 | paste -sd, -)"
hubctl get managedclusterset "${CLUSTER_SET}" >/dev/null 2>&1 || \
  "${CLUSTERADM}" create clusterset "${CLUSTER_SET}" --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}"
"${CLUSTERADM}" clusterset set "${CLUSTER_SET}" --clusters "${names}" --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}"
for s in "${SPOKES[@]}"; do
  IFS=: read -r _ _ mc jurisdiction _ <<<"${s}"
  for _ in $(seq 1 60); do
    got="$(hubctl get managedcluster "${mc}" -o jsonpath='{.status.clusterClaims[?(@.name=="jurisdiction.agentidp.io")].value}')"
    [[ "${got}" == "${jurisdiction}" ]] && break
    sleep 5
  done
  [[ "${got}" == "${jurisdiction}" ]] || { echo "${mc}: jurisdiction claim never reached the hub" >&2; exit 1; }
done
hubctl get managedclusters
log "GKE fleet ready — KUBECONFIG=${FLEET_KUBECONFIG}, hub context ${HUB_CONTEXT}"
