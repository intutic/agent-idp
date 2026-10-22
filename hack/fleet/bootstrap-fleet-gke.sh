#!/usr/bin/env bash
# M23 live GKE lane: the same fleet the kind lane builds, across real GKE clusters in real
# regions (hub us-west1, spokes europe-west1 / us-east1, and — M23b — a tenant-reserved spoke).
# Proves what kind cannot: the klusterlet reaching a hub over the public internet, and
# placement across real regions.
#
# Prerequisites, because this lane costs real money and cannot build its own inputs:
#   1. the GKE clusters already created — one per HUB/SPOKES entry, so four by default (one
#      node each is enough; the lane was verified on e2-standard-2, which is 2 vCPU — GKE's own
#      system pods leave ~1.2 of them). Override SPOKES (space-separated entries) to run a
#      smaller lane: the M23b gate alone needs the hub, the EU spoke and the reserved spoke;
#   2. the operator image cross-built for linux/amd64 and pushed where those clusters can pull
#      it, e.g. docker buildx build --platform=linux/amd64 --push -t "${IMAGE_REPO}:${IMAGE_TAG}" .
#   3. WITH_SUBSTRATE=1 (Part 1 S7) only: the spokes named in SUBSTRATE_SPOKES (default the EU
#      spoke) must serve PodCertificateRequests and ClusterTrustBundles, which Agent Substrate
#      needs and GKE serves only as unstable APIs — create those clusters with
#        --enable-kubernetes-unstable-apis=certificates.k8s.io/v1beta1/podcertificaterequests,certificates.k8s.io/v1beta1/clustertrustbundles
#      on a version that has them (checked at run time below; the lane stops if they are absent).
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
RESERVED_TENANT="${RESERVED_TENANT:-acme}"
# gke cluster:zone:ManagedCluster name:jurisdiction:region[:tenant] — a spoke with a tenant
# field joins ClusterSet tenant-<tenant> and claims tenant.agentidp.io=<tenant> (M23b); see
# bootstrap-fleet.sh for why it deliberately shares the EU jurisdiction with the EU spoke.
HUB="${HUB:-aidp-m23-hub:us-west1-b}"
if [[ -z "${SPOKES:-}" ]]; then
  SPOKES=("aidp-m23-eu:europe-west1-b:agentidp-spoke-eu:EU:eu-west" "aidp-m23-us:us-east1-b:agentidp-spoke-us:US:us-east"
    "aidp-m23-${RESERVED_TENANT}:europe-west1-b:agentidp-spoke-${RESERVED_TENANT}:EU:eu-west:${RESERVED_TENANT}")
else
  read -r -a SPOKES <<<"${SPOKES[*]}"
fi
clusterset_for() { if [[ -n "$1" ]]; then echo "tenant-$1"; else echo "${CLUSTER_SET}"; fi; }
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
  IFS=: read -r name zone mc _ _ _ <<<"${s}"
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
  IFS=: read -r name zone mc jurisdiction region tenant <<<"${s}"
  ctx="gke-${mc}"
  spokectl() { kubectl --kubeconfig "${FLEET_KUBECONFIG}" --context "${ctx}" "$@"; }

  substrate_values=()
  if [[ "${WITH_SUBSTRATE:-0}" == "1" && " ${SUBSTRATE_SPOKES:-agentidp-spoke-eu} " == *" ${mc} "* ]]; then
    if ! spokectl get --raw /apis/certificates.k8s.io/v1beta1 2>/dev/null | grep -q podcertificaterequests; then
      echo "${mc} does not serve PodCertificateRequests: recreate ${name} with the unstable APIs in prerequisite 3" >&2
      exit 1
    fi
    log "${mc}: Agent Substrate ${SUBSTRATE_VERSION} + kagent ${KAGENT_V1_VERSION}"
    adk_image="$(KUBECONFIG="${FLEET_KUBECONFIG}" KUBE_CONTEXT="${ctx}" "${ROOT_DIR}/hack/kind/install-kagent-v1.sh" \
      | tee /dev/stderr | sed -n 's/^KAGENT_ADK_IMAGE=//p' | tail -1)"
    [[ -n "${adk_image}" ]] || { echo "${mc}: install-kagent-v1.sh printed no KAGENT_ADK_IMAGE" >&2; exit 1; }
    substrate_values=(-f "${ROOT_DIR}/hack/fleet/spoke-values-substrate.yaml" --set-string "kagent.adkImage=${adk_image}")
  fi

  log "${mc} (${name}, ${zone}): operator, spoke profile"
  spokectl apply --server-side --force-conflicts -f "${CHART_DIR}/crds/" >/dev/null
  helm upgrade --install agentidp "${CHART_DIR}" --kubeconfig "${FLEET_KUBECONFIG}" --kube-context "${ctx}" \
    -n "${NS}" --create-namespace -f "${ROOT_DIR}/hack/fleet/spoke-values.yaml" \
    ${substrate_values[@]+"${substrate_values[@]}"} \
    --set operator.image.repository="${IMAGE_REPO}" --set operator.image.tag="${IMAGE_TAG}" \
    --wait --timeout 10m

  log "${mc}: join the hub over the public internet"
  if ! hubctl get managedcluster "${mc}" >/dev/null 2>&1; then
    "${CLUSTERADM}" join --hub-token "${HUB_TOKEN}" --hub-apiserver "${HUB_APISERVER}" \
      --cluster-name "${mc}" --bundle-version "${OCM_VERSION}" --wait \
      --kubeconfig "${FLEET_KUBECONFIG}" --context "${ctx}"
  fi
  "${CLUSTERADM}" accept --clusters "${mc}" --wait --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}"

  log "${mc}: ClusterClaims ${jurisdiction}/${region}${tenant:+ (reserved for tenant ${tenant})}"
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
  if [[ -n "${tenant}" ]]; then
    cat <<EOF | spokectl apply -f -
apiVersion: cluster.open-cluster-management.io/v1alpha1
kind: ClusterClaim
metadata:
  name: tenant.agentidp.io
spec:
  value: ${tenant}
EOF
  else
    spokectl delete clusterclaim tenant.agentidp.io --ignore-not-found >/dev/null
  fi
done

log "5/5: ClusterSets + claim sync"
for s in "${SPOKES[@]}"; do
  IFS=: read -r _ _ mc _ _ tenant <<<"${s}"
  set_name="$(clusterset_for "${tenant}")"
  hubctl get managedclusterset "${set_name}" >/dev/null 2>&1 || \
    "${CLUSTERADM}" create clusterset "${set_name}" --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}"
  "${CLUSTERADM}" clusterset set "${set_name}" --clusters "${mc}" --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}"
done
# FleetClusters: the hub's own record of each spoke; placement trusts these, not its claims.
for s in "${SPOKES[@]}"; do
  IFS=: read -r _ _ mc jurisdiction region tenant <<<"${s}"
  # The FleetCluster webhook refuses a reservation for a Tenant that does not exist.
  [[ -z "${tenant}" ]] || hubctl get tenant "${tenant}" >/dev/null 2>&1 || \
    printf 'apiVersion: platform.agentidp.io/v1beta1\nkind: Tenant\nmetadata: {name: %s}\nspec: {isolationMode: cluster}\n' "${tenant}" | hubctl apply -f - >/dev/null
  cat <<EOF | hubctl apply -f -
apiVersion: platform.agentidp.io/v1beta1
kind: FleetCluster
metadata:
  name: ${mc}
spec:
  backend: {ocm: {managedCluster: ${mc}}}
  jurisdiction: ${jurisdiction}
  region: ${region}
  operator: Platform
${tenant:+  tenant: ${tenant}}
EOF
done
claim_synced() { # cluster claim expected
  local got=""
  for _ in $(seq 1 60); do
    got="$(hubctl get managedcluster "$1" -o jsonpath="{.status.clusterClaims[?(@.name==\"$2\")].value}")"
    [[ "${got}" == "$3" ]] && return 0
    sleep 5
  done
  echo "$1: claim $2=$3 never reached the hub (got '${got}')" >&2
  return 1
}
for s in "${SPOKES[@]}"; do
  IFS=: read -r _ _ mc jurisdiction _ tenant <<<"${s}"
  claim_synced "${mc}" jurisdiction.agentidp.io "${jurisdiction}"
  [[ -z "${tenant}" ]] || claim_synced "${mc}" tenant.agentidp.io "${tenant}"
done
hubctl get managedclusters
hubctl get managedclustersets
log "GKE fleet ready — KUBECONFIG=${FLEET_KUBECONFIG}, hub context ${HUB_CONTEXT}"
