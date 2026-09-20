#!/usr/bin/env bash
# M23/D13: stands up the Open Cluster Management fleet lane on top of an existing dev cluster.
#
#   hub   = the kind cluster hack/kind/bootstrap.sh already built (agentidp): gains the OCM
#           cluster manager; its operator places agents with spec.placement.
#   spokes = two new, light kind clusters, one per jurisdiction, each running the klusterlet,
#           the operator in its spoke profile (hack/fleet/spoke-values.yaml), and ClusterClaims
#           declaring jurisdiction.agentidp.io / region.agentidp.io.
#
# Deliberately separate from hack/kind/bootstrap.sh: the fleet lane is opt-in and heavier.
#
# SAFETY: every kubectl/helm/clusteradm call passes --kubeconfig "${FLEET_KUBECONFIG}" and an
# explicit --context/--kube-context. Nothing here reads the ambient kubeconfig — the single-
# cluster bootstrap learned that lesson when its ambient context drifted to a real cluster.
#
# Idempotent: reruns skip clusters/joins that already exist.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=../versions.env
source "${ROOT_DIR}/hack/versions.env"

HUB_CLUSTER="${HUB_CLUSTER:-agentidp}"
HUB_CONTEXT="kind-${HUB_CLUSTER}"
CLUSTER_SET="${CLUSTER_SET:-agentidp-fleet}"
AGENTIDP_NAMESPACE="agentidp-system"
FLEET_KUBECONFIG="${FLEET_KUBECONFIG:-${TMPDIR:-/tmp}/agentidp-fleet.kubeconfig}"
CLUSTERADM="${CLUSTERADM:-${ROOT_DIR}/bin/clusteradm}"
CHART_DIR="${ROOT_DIR}/charts/agent-idp"
# name:jurisdiction:region — the ManagedCluster name equals the kind cluster name.
SPOKES=("agentidp-spoke-eu:EU:eu-west" "agentidp-spoke-us:US:us-east")

log() { printf '\n==> %s\n' "$*"; }
hubctl() { kubectl --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}" "$@"; }

if [[ ! -x "${CLUSTERADM}" ]]; then
  log "installing clusteradm ${CLUSTERADM_VERSION} into bin/"
  GOBIN="${ROOT_DIR}/bin" go install "open-cluster-management.io/clusteradm/cmd/clusteradm@${CLUSTERADM_VERSION}"
fi

if ! kind get clusters | grep -qx "${HUB_CLUSTER}"; then
  echo "hub kind cluster ${HUB_CLUSTER} not found — run hack/kind/bootstrap.sh first" >&2
  exit 1
fi
kind export kubeconfig --name "${HUB_CLUSTER}" --kubeconfig "${FLEET_KUBECONFIG}"

log "1/4: OCM cluster manager ${OCM_VERSION} on hub ${HUB_CONTEXT}"
if ! hubctl get clustermanager cluster-manager >/dev/null 2>&1; then
  "${CLUSTERADM}" init --wait --bundle-version "${OCM_VERSION}" \
    --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}"
fi
HUB_TOKEN="$("${CLUSTERADM}" get token --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}" -o json \
  | python3 -c 'import json,sys; print(json.load(sys.stdin)["hub-token"])')"
HUB_APISERVER="$(hubctl config view --minify -o jsonpath='{.clusters[0].cluster.server}')"

log "2/4: spoke clusters"
for spoke in "${SPOKES[@]}"; do
  IFS=: read -r name jurisdiction region <<<"${spoke}"
  ctx="kind-${name}"
  spokectl() { kubectl --kubeconfig "${FLEET_KUBECONFIG}" --context "${ctx}" "$@"; }

  if ! kind get clusters | grep -qx "${name}"; then
    kind create cluster --name "${name}" --image "${KIND_NODE_IMAGE}" --kubeconfig "${FLEET_KUBECONFIG}"
  fi
  kind export kubeconfig --name "${name}" --kubeconfig "${FLEET_KUBECONFIG}"

  log "${name}: operator (spoke profile)"
  kind load docker-image ghcr.io/intutic/controller:dev --name "${name}"
  spokectl apply --server-side --force-conflicts -f "${CHART_DIR}/crds/" >/dev/null
  helm upgrade --install agentidp "${CHART_DIR}" \
    --kubeconfig "${FLEET_KUBECONFIG}" --kube-context "${ctx}" \
    -n "${AGENTIDP_NAMESPACE}" --create-namespace \
    -f "${ROOT_DIR}/hack/fleet/spoke-values.yaml" --wait --timeout 5m
  # Floating :dev tag: force the rollout so a rerun runs what was just loaded.
  spokectl -n "${AGENTIDP_NAMESPACE}" rollout restart deployment/agentidp-controller-manager
  spokectl -n "${AGENTIDP_NAMESPACE}" rollout status deployment/agentidp-controller-manager --timeout=180s

  log "${name}: join hub as ManagedCluster ${name}"
  if ! hubctl get managedcluster "${name}" >/dev/null 2>&1; then
    # --force-internal-endpoint-lookup: the klusterlet reaches the hub at the address in the
    # hub's kube-public/cluster-info (https://<hub>-control-plane:6443), resolvable across kind
    # clusters on the shared "kind" Docker network; HUB_APISERVER is only the CLI's own address.
    "${CLUSTERADM}" join --hub-token "${HUB_TOKEN}" --hub-apiserver "${HUB_APISERVER}" \
      --cluster-name "${name}" --force-internal-endpoint-lookup --bundle-version "${OCM_VERSION}" --wait \
      --kubeconfig "${FLEET_KUBECONFIG}" --context "${ctx}"
  fi
  "${CLUSTERADM}" accept --clusters "${name}" --wait --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}"

  log "${name}: ClusterClaims ${jurisdiction}/${region}"
  spokectl wait --for=condition=Established crd/clusterclaims.cluster.open-cluster-management.io --timeout=120s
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

log "3/4: ClusterSet ${CLUSTER_SET}"
spoke_names="$(printf '%s\n' "${SPOKES[@]}" | cut -d: -f1 | paste -sd, -)"
if ! hubctl get managedclusterset "${CLUSTER_SET}" >/dev/null 2>&1; then
  "${CLUSTERADM}" create clusterset "${CLUSTER_SET}" --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}"
fi
"${CLUSTERADM}" clusterset set "${CLUSTER_SET}" --clusters "${spoke_names}" \
  --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}"

log "4/4: waiting for every spoke's claims to reach the hub"
for spoke in "${SPOKES[@]}"; do
  IFS=: read -r name jurisdiction _ <<<"${spoke}"
  for _ in $(seq 1 60); do
    got="$(hubctl get managedcluster "${name}" -o jsonpath='{.status.clusterClaims[?(@.name=="jurisdiction.agentidp.io")].value}')"
    [[ "${got}" == "${jurisdiction}" ]] && break
    sleep 5
  done
  [[ "${got}" == "${jurisdiction}" ]] || { echo "${name}: jurisdiction claim never synced to the hub" >&2; exit 1; }
done
hubctl get managedclusters

log "fleet ready — kubeconfig: ${FLEET_KUBECONFIG} (contexts ${HUB_CONTEXT}, $(printf 'kind-%s ' ${spoke_names//,/ }))"
