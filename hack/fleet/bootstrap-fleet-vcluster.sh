#!/usr/bin/env bash
# Provider-hub slice 10: a vCluster as a fleet spoke, a tier below a dedicated cluster. Run after
# the OCM lane (hack/fleet/bootstrap-fleet.sh; make fleet-up-vcluster runs both).
#
# Each spoke in VCLUSTER_SPOKES is an OSS vCluster (loft-sh/vcluster ${VCLUSTER_VERSION}, shared
# nodes) in namespace vc-<name> on the hub's kind cluster. It joins the hub through OCM like a kind
# spoke, runs the operator in its spoke profile (hack/fleet/spoke-values.yaml), and claims its
# jurisdiction and region; the hub records it as a FleetCluster. Its pods run on the hub's nodes,
# so the images the dev bootstrap loaded serve it as they are.
#
# A vCluster spoke offers agent-sandbox classes only (the host's RuntimeClasses are synced into
# it); Agent Substrate cannot run in one, since its node agent owns host paths the host's Substrate
# already holds (docs/roadmap/provider-hub.md).
#
# The host reaches each vCluster's API through a supervised port-forward; the fleet kubeconfig
# gets a context kind-<name> for it, as the fleet specs expect.
#
# SAFETY: every kubectl/helm/clusteradm call passes --kubeconfig and an explicit context; nothing
# reads the ambient kubeconfig. Idempotent: reruns skip what exists.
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
# name:jurisdiction:region:local-port, space-separated. SG is a jurisdiction no kind spoke claims.
VCLUSTER_SPOKES="${VCLUSTER_SPOKES:-agentidp-spoke-vc:SG:ap-southeast:16443}"
VCLUSTER_WORK="${VCLUSTER_WORK:-${TMPDIR:-/tmp}/agentidp-vcluster}"

log() { printf '\n==> %s\n' "$*"; }
hubctl() { kubectl --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}" "$@"; }

[[ -f "${FLEET_KUBECONFIG}" ]] || { echo "no fleet kubeconfig at ${FLEET_KUBECONFIG}: run hack/fleet/bootstrap-fleet.sh first" >&2; exit 1; }
hubctl get clustermanager cluster-manager >/dev/null || { echo "the hub runs no OCM cluster manager: run hack/fleet/bootstrap-fleet.sh first" >&2; exit 1; }
mkdir -p "${VCLUSTER_WORK}"
helm repo add loft https://charts.loft.sh >/dev/null 2>&1 || true
helm repo update loft >/dev/null
HUB_TOKEN="$("${CLUSTERADM}" get token --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}" -o json \
  | python3 -c 'import json,sys; print(json.load(sys.stdin)["hub-token"])')"
HUB_APISERVER="$(hubctl config view --minify -o jsonpath='{.clusters[0].cluster.server}')"

for spoke in ${VCLUSTER_SPOKES}; do
  IFS=: read -r name jurisdiction region port <<<"${spoke}"
  ns="vc-${name}" ctx="kind-${name}"
  spokectl() { kubectl --kubeconfig "${FLEET_KUBECONFIG}" --context "${ctx}" "$@"; }

  log "${name}: vCluster ${VCLUSTER_VERSION} in ${HUB_CONTEXT}/${ns}"
  helm upgrade --install "${name}" loft/vcluster --version "${VCLUSTER_VERSION}" \
    --kube-context "${HUB_CONTEXT}" --kubeconfig "${FLEET_KUBECONFIG}" -n "${ns}" --create-namespace \
    --set sync.fromHost.runtimeClasses.enabled=true --wait --timeout 6m >/dev/null
  for _ in $(seq 1 60); do hubctl -n "${ns}" get secret "vc-${name}" >/dev/null 2>&1 && break; sleep 2; done

  # The host's way in: a port-forward, restarted if it drops. Stop a previous loop and its kubectl
  # (killing the loop alone orphans the kubectl, which keeps the port).
  pid_file="${VCLUSTER_WORK}/${name}.pid"
  if [[ -f "${pid_file}" ]]; then
    loop="$(cat "${pid_file}")"; kids="$(pgrep -P "${loop}" || true)"
    kill "${loop}" 2>/dev/null || true
    # shellcheck disable=SC2086 # one pid per word
    [[ -z "${kids}" ]] || kill ${kids} 2>/dev/null || true
  fi
  ( while true; do
      kubectl --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}" -n "${ns}" \
        port-forward "svc/${name}" "${port}:443" >/dev/null 2>&1
      sleep 1
    done ) &
  echo $! >"${pid_file}"

  # Its kubeconfig, renamed to context kind-<name> and pointed at the port-forward, merged into
  # the fleet kubeconfig.
  hubctl -n "${ns}" get secret "vc-${name}" -o jsonpath='{.data.config}' | base64 -d >"${VCLUSTER_WORK}/${name}.raw"
  KUBECONFIG="${VCLUSTER_WORK}/${name}.raw" kubectl config view --raw -o json | python3 -c '
import json, sys
name, port = sys.argv[1], sys.argv[2]
c = json.load(sys.stdin)
c["clusters"][0]["name"] = c["users"][0]["name"] = "vcluster-" + name
c["clusters"][0]["cluster"]["server"] = "https://127.0.0.1:" + port
c["contexts"] = [{"name": "kind-" + name, "context": {"cluster": "vcluster-" + name, "user": "vcluster-" + name}}]
c["current-context"] = "kind-" + name
json.dump(c, sys.stdout)' "${name}" "${port}" >"${VCLUSTER_WORK}/${name}.kubeconfig"
  KUBECONFIG="${FLEET_KUBECONFIG}:${VCLUSTER_WORK}/${name}.kubeconfig" kubectl config view --flatten --raw >"${VCLUSTER_WORK}/merged"
  mv "${VCLUSTER_WORK}/merged" "${FLEET_KUBECONFIG}"
  for _ in $(seq 1 30); do spokectl get --raw /readyz >/dev/null 2>&1 && break; sleep 1; done
  spokectl get --raw /readyz >/dev/null

  log "${name}: join hub as ManagedCluster ${name}"
  if ! spokectl get klusterlet klusterlet >/dev/null 2>&1; then
    # --force-internal-endpoint-lookup: the klusterlet runs on the hub's own nodes and reaches its
    # API at the address in kube-public/cluster-info, as a kind spoke's does.
    "${CLUSTERADM}" join --hub-token "${HUB_TOKEN}" --hub-apiserver "${HUB_APISERVER}" \
      --cluster-name "${name}" --force-internal-endpoint-lookup --bundle-version "${OCM_VERSION}" --wait \
      --kubeconfig "${FLEET_KUBECONFIG}" --context "${ctx}"
  fi
  if [[ "$(hubctl get managedcluster "${name}" -o jsonpath='{.spec.hubAcceptsClient}' 2>/dev/null)" != "true" ]]; then
    "${CLUSTERADM}" accept --clusters "${name}" --wait --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}"
  fi
  "${CLUSTERADM}" clusterset set "${CLUSTER_SET}" --clusters "${name}" --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}"

  log "${name}: operator (spoke profile)"
  spokectl apply --server-side --force-conflicts -f "${CHART_DIR}/crds/" >/dev/null
  helm upgrade --install agentidp "${CHART_DIR}" --kubeconfig "${FLEET_KUBECONFIG}" --kube-context "${ctx}" \
    -n "${AGENTIDP_NAMESPACE}" --create-namespace -f "${ROOT_DIR}/hack/fleet/spoke-values.yaml" --wait --timeout 5m
  spokectl -n "${AGENTIDP_NAMESPACE}" rollout restart deployment/agentidp-controller-manager
  spokectl -n "${AGENTIDP_NAMESPACE}" rollout status deployment/agentidp-controller-manager --timeout=180s

  log "${name}: ClusterClaims ${jurisdiction}/${region}, FleetCluster"
  spokectl wait --for=condition=Established crd/clusterclaims.cluster.open-cluster-management.io --timeout=120s
  printf 'apiVersion: cluster.open-cluster-management.io/v1alpha1\nkind: ClusterClaim\nmetadata: {name: jurisdiction.agentidp.io}\nspec: {value: %s}\n---\napiVersion: cluster.open-cluster-management.io/v1alpha1\nkind: ClusterClaim\nmetadata: {name: region.agentidp.io}\nspec: {value: %s}\n' \
    "${jurisdiction}" "${region}" | spokectl apply -f -
  printf 'apiVersion: platform.agentidp.io/v1beta1\nkind: FleetCluster\nmetadata: {name: %s}\nspec:\n  backend: {ocm: {managedCluster: %s}}\n  jurisdiction: %s\n  region: %s\n  operator: Platform\n' \
    "${name}" "${name}" "${jurisdiction}" "${region}" | hubctl apply -f -
  for _ in $(seq 1 60); do
    [[ "$(hubctl get managedcluster "${name}" -o jsonpath='{.status.clusterClaims[?(@.name=="jurisdiction.agentidp.io")].value}')" == "${jurisdiction}" ]] && break
    sleep 5
  done
done
hubctl get managedclusters
log "vCluster spokes ready — kubeconfig: ${FLEET_KUBECONFIG}"
