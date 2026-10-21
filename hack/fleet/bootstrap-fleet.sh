#!/usr/bin/env bash
# M23/D13: stands up the Open Cluster Management fleet lane on top of an existing dev cluster.
#
#   hub   = the kind cluster hack/kind/bootstrap.sh already built (agentidp): gains the OCM
#           cluster manager; its operator places agents with spec.placement.
#   spokes = three new, light kind clusters, each running the klusterlet, the operator in its
#           spoke profile (hack/fleet/spoke-values.yaml) — the ones in SUBSTRATE_SPOKES (default
#           the EU spoke) also kagent 1.0 on Agent Substrate — and ClusterClaims declaring
#           jurisdiction.agentidp.io / region.agentidp.io: two shared spokes (EU, US) in the
#           agentidp-fleet ClusterSet, and one RESERVED spoke (M23b) in its own ClusterSet
#           tenant-<RESERVED_TENANT>, additionally claiming tenant.agentidp.io=<RESERVED_TENANT>
#           — the cluster a Tenant with isolationMode=cluster gets placed onto, and nobody else.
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
RESERVED_TENANT="${RESERVED_TENANT:-acme}"
# name:jurisdiction:region[:tenant] — the ManagedCluster name equals the kind cluster name. A
# spoke with a tenant field joins ClusterSet tenant-<tenant> instead of ${CLUSTER_SET}: a
# reserved cluster is in exactly one set, and that set is the tenant's. It shares the EU
# jurisdiction with the EU spoke on purpose, so the gate proves the tenant claim — not the
# jurisdiction — is what keeps the two apart.
SPOKES=("agentidp-spoke-eu:EU:eu-west" "agentidp-spoke-us:US:us-east" "agentidp-spoke-${RESERVED_TENANT}:EU:eu-west:${RESERVED_TENANT}")
# Part 1 S7: spokes that also run kagent 1.0 on Agent Substrate (created from
# hack/fleet/kind-spoke-substrate.yaml, Substrate + kagent via hack/kind/install-kagent-v1.sh,
# chart with hack/fleet/spoke-values-substrate.yaml), so a placed Declarative agent runs there
# the way it does on the hub. Space-separated; empty for none. The other spokes stay operator-only.
SUBSTRATE_SPOKES="${SUBSTRATE_SPOKES-agentidp-spoke-eu}"
is_substrate_spoke() { [[ " ${SUBSTRATE_SPOKES} " == *" $1 "* ]]; }
clusterset_for() { if [[ -n "$1" ]]; then echo "tenant-$1"; else echo "${CLUSTER_SET}"; fi; }

log() { printf '\n==> %s\n' "$*"; }
hubctl() { kubectl --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}" "$@"; }

# Reinstalled when the pin moves: a bin/clusteradm of another release would install that
# release's bundle defaults alongside the pinned --bundle-version.
if [[ ! -x "${CLUSTERADM}" ]] || ! "${CLUSTERADM}" version 2>/dev/null | grep -Eq "clusteradm[[:space:]]+version[[:space:]]+:${CLUSTERADM_VERSION}\$"; then
  log "installing clusteradm ${CLUSTERADM_VERSION} into bin/"
  GOBIN="${ROOT_DIR}/bin" go install "open-cluster-management.io/clusteradm/cmd/clusteradm@${CLUSTERADM_VERSION}"
fi

if ! kind get clusters | grep -x "${HUB_CLUSTER}" >/dev/null; then  # not -q: see hack/kind/bootstrap.sh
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
  IFS=: read -r name jurisdiction region tenant <<<"${spoke}"
  ctx="kind-${name}"
  spokectl() { kubectl --kubeconfig "${FLEET_KUBECONFIG}" --context "${ctx}" "$@"; }

  spoke_config=()
  if is_substrate_spoke "${name}"; then
    spoke_config=(--config "${ROOT_DIR}/hack/fleet/kind-spoke-substrate.yaml")
  fi
  if ! kind get clusters | grep -x "${name}" >/dev/null; then
    kind create cluster --name "${name}" --image "${KIND_NODE_IMAGE}" --kubeconfig "${FLEET_KUBECONFIG}" ${spoke_config[@]+"${spoke_config[@]}"}
  fi
  kind export kubeconfig --name "${name}" --kubeconfig "${FLEET_KUBECONFIG}"

  substrate_values=()
  if is_substrate_spoke "${name}"; then
    # A spoke created before it was named in SUBSTRATE_SPOKES lacks the feature gates, which
    # cannot be turned on in place: every Substrate pod would crash-loop on its credential bundle.
    if ! spokectl get --raw /apis/certificates.k8s.io/v1beta1 2>/dev/null | grep podcertificaterequests >/dev/null; then
      echo "${name} does not serve PodCertificateRequests; recreate it: kind delete cluster --name ${name}" >&2
      exit 1
    fi
    log "${name}: Agent Substrate ${SUBSTRATE_VERSION} + kagent ${KAGENT_V1_VERSION}"
    adk_image="$(KUBECONFIG="${FLEET_KUBECONFIG}" KUBE_CONTEXT="${ctx}" "${ROOT_DIR}/hack/kind/install-kagent-v1.sh" \
      | tee /dev/stderr | sed -n 's/^KAGENT_ADK_IMAGE=//p' | tail -1)"
    [[ -n "${adk_image}" ]] || { echo "${name}: install-kagent-v1.sh printed no KAGENT_ADK_IMAGE" >&2; exit 1; }
    substrate_values=(-f "${ROOT_DIR}/hack/fleet/spoke-values-substrate.yaml" --set-string "kagent.adkImage=${adk_image}")
  fi

  log "${name}: operator (spoke profile)"
  kind load docker-image ghcr.io/intutic/controller:dev --name "${name}"
  spokectl apply --server-side --force-conflicts -f "${CHART_DIR}/crds/" >/dev/null
  helm upgrade --install agentidp "${CHART_DIR}" \
    --kubeconfig "${FLEET_KUBECONFIG}" --kube-context "${ctx}" \
    -n "${AGENTIDP_NAMESPACE}" --create-namespace \
    -f "${ROOT_DIR}/hack/fleet/spoke-values.yaml" ${substrate_values[@]+"${substrate_values[@]}"} --wait --timeout 5m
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
  # Accept once. On a rerun the cluster is already accepted, there is no CSR left to approve, and
  # `accept --wait` waits for one until it times out (found re-running the fleet for kagent alpha4).
  if [[ "$(hubctl get managedcluster "${name}" -o jsonpath='{.spec.hubAcceptsClient}' 2>/dev/null)" != "true" ]]; then
    "${CLUSTERADM}" accept --clusters "${name}" --wait --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}"
  fi

  log "${name}: ClusterClaims ${jurisdiction}/${region}${tenant:+ (reserved for tenant ${tenant})}"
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
    # A rerun after a spoke stops being reserved must not leave the claim behind.
    spokectl delete clusterclaim tenant.agentidp.io --ignore-not-found >/dev/null
  fi
done

log "3/4: ClusterSets"
for spoke in "${SPOKES[@]}"; do
  IFS=: read -r name _ _ tenant <<<"${spoke}"
  set_name="$(clusterset_for "${tenant}")"
  if ! hubctl get managedclusterset "${set_name}" >/dev/null 2>&1; then
    "${CLUSTERADM}" create clusterset "${set_name}" --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}"
  fi
  # A ManagedCluster belongs to exactly one set (a label); setting it moves it.
  "${CLUSTERADM}" clusterset set "${set_name}" --clusters "${name}" \
    --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}"
done

log "3b/4: FleetClusters (the hub's own record of each spoke: placement trusts these, not its claims)"
for spoke in "${SPOKES[@]}"; do
  IFS=: read -r name jurisdiction region tenant <<<"${spoke}"
  # apply owns every field it wrote: a rerun without a tenant drops a stale reservation.
  cat <<EOF | hubctl apply -f -
apiVersion: platform.agentidp.io/v1beta1
kind: FleetCluster
metadata:
  name: ${name}
spec:
  backend: {ocm: {managedCluster: ${name}}}
  jurisdiction: ${jurisdiction}
  region: ${region}
  operator: Platform
${tenant:+  tenant: ${tenant}}
EOF
done

log "4/4: waiting for every spoke's claims to reach the hub"
claim_synced() { # cluster claim expected
  local got=""
  for _ in $(seq 1 60); do
    got="$(hubctl get managedcluster "$1" -o jsonpath="{.status.clusterClaims[?(@.name==\"$2\")].value}")"
    [[ "${got}" == "$3" ]] && return 0
    sleep 5
  done
  echo "$1: claim $2=$3 never synced to the hub (got '${got}')" >&2
  return 1
}
for spoke in "${SPOKES[@]}"; do
  IFS=: read -r name jurisdiction _ tenant <<<"${spoke}"
  claim_synced "${name}" jurisdiction.agentidp.io "${jurisdiction}"
  [[ -z "${tenant}" ]] || claim_synced "${name}" tenant.agentidp.io "${tenant}"
done
hubctl get managedclusters
hubctl get managedclustersets

spoke_names="$(printf '%s\n' "${SPOKES[@]}" | cut -d: -f1 | paste -sd, -)"
log "fleet ready — kubeconfig: ${FLEET_KUBECONFIG} (contexts ${HUB_CONTEXT}, $(printf 'kind-%s ' ${spoke_names//,/ }))"
