#!/usr/bin/env bash
# Fleet v2 F4: stands up the Karmada fleet lane on top of an existing dev cluster.
#
#   hub    = the kind cluster hack/kind/bootstrap.sh built (agentidp). It hosts the Karmada control
#            plane (karmadactl init: karmada-apiserver on NodePort 32443) and its operator places
#            agents there through the kubeconfig Secret fleet.karmada.kubeconfigSecret names.
#   spokes = three light kind clusters with the same names, profile and jurisdictions as the OCM
#            lane (hack/fleet/bootstrap-fleet.sh), registered with Karmada in Pull mode by
#            `karmadactl register` (the least-privilege registration since v1.12) and with the
#            agent's --report-secrets=None, so the control plane holds no member credential.
#            Each gets a FleetCluster recording its Karmada name and UID.
#
# The two lanes share spoke names, so the fleet specs (M23–M23f) run unchanged against either:
# run them one at a time. This script refuses spokes that are still OCM-managed (delete them with
# `make fleet-down` first). The mixed lane is the exception: with KARMADA_SPOKES it registers
# spokes of other names next to a running OCM lane, and one agent can then span both (M23e).
#
# karmadactl dials the Karmada API server and the members at their node addresses on the kind
# network, which the host cannot reach on Docker Desktop, so it runs in a throwaway container on
# that network (its linux build, static). The host reaches karmada-apiserver through a supervised
# port-forward (KARMADA_LOCAL_PORT); KARMADA_KUBECONFIG (karmada-apiserver.host.config) points at it.
#
# SAFETY: every kubectl/helm/karmadactl call passes --kubeconfig and an explicit context; nothing
# reads the ambient kubeconfig. Idempotent: reruns skip what exists.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=../versions.env
source "${ROOT_DIR}/hack/versions.env"

HUB_CLUSTER="${HUB_CLUSTER:-agentidp}"
HUB_CONTEXT="kind-${HUB_CLUSTER}"
AGENTIDP_NAMESPACE="agentidp-system"
FLEET_KUBECONFIG="${FLEET_KUBECONFIG:-${TMPDIR:-/tmp}/agentidp-fleet.kubeconfig}"
KARMADA_DATA="${KARMADA_DATA:-${TMPDIR:-/tmp}/agentidp-karmada}"
# karmada-apiserver.config is karmadactl's (the node address); the host copy goes through the
# port-forward.
KARMADA_KUBECONFIG="${KARMADA_DATA}/karmada-apiserver.host.config"
KARMADA_LOCAL_PORT="${KARMADA_LOCAL_PORT:-15443}"
# init replaces KARMADA_DATA wholesale; what must survive it lives beside it.
KARMADA_WORK="${KARMADA_DATA}-work"
KARMADA_SECRET="agentidp-karmada-kubeconfig"
CHART_DIR="${ROOT_DIR}/charts/agent-idp"
RESERVED_TENANT="${RESERVED_TENANT:-acme}"
SPOKES=("agentidp-spoke-eu:EU:eu-west" "agentidp-spoke-us:US:us-east" "agentidp-spoke-${RESERVED_TENANT}:EU:eu-west:${RESERVED_TENANT}")
# KARMADA_SPOKES (space-separated, same name:jurisdiction:region[:tenant] form) replaces them: the
# mixed lane (make fleet-up-mixed) registers one spoke of its own beside the OCM lane's three.
if [[ -n "${KARMADA_SPOKES:-}" ]]; then read -r -a SPOKES <<<"${KARMADA_SPOKES}"; fi
SUBSTRATE_SPOKES="${SUBSTRATE_SPOKES-agentidp-spoke-eu}"

log() { printf '\n==> %s\n' "$*"; }
hubctl() { kubectl --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}" "$@"; }
kctl() { kubectl --kubeconfig "${KARMADA_KUBECONFIG}" "$@"; }
# shellcheck source=lib-spoke.sh
source "${ROOT_DIR}/hack/fleet/lib-spoke.sh"

# shellcheck source=lib-karmada.sh
source "${ROOT_DIR}/hack/fleet/lib-karmada.sh"

kind get clusters | grep -x "${HUB_CLUSTER}" >/dev/null || { echo "hub kind cluster ${HUB_CLUSTER} not found — run hack/kind/bootstrap.sh first" >&2; exit 1; }
kind export kubeconfig --name "${HUB_CLUSTER}" --kubeconfig "${FLEET_KUBECONFIG}"
for spoke in "${SPOKES[@]}"; do
  IFS=: read -r name _ <<<"${spoke}"
  if kind get clusters | grep -x "${name}" >/dev/null && \
     kubectl --kubeconfig "${FLEET_KUBECONFIG}" --context "kind-${name}" get ns open-cluster-management-agent >/dev/null 2>&1; then
    echo "${name} is an OCM spoke; the lanes share spoke names. Run 'make fleet-down' first." >&2
    exit 1
  fi
done

log "1/4: Karmada ${KARMADA_VERSION} control plane on hub ${HUB_CONTEXT}"
mkdir -p "${KARMADA_DATA}" "${KARMADA_WORK}"
kind get kubeconfig --internal --name "${HUB_CLUSTER}" >"${KARMADA_WORK}/hub-internal.config"
# The controller manager is the last thing init creates: without it, init did not finish.
if ! hubctl -n karmada-system get deployment karmada-controller-manager >/dev/null 2>&1; then
  karmadactl_ init --kubeconfig "${KARMADA_WORK}/hub-internal.config" \
    --karmada-data "${KARMADA_DATA}" --karmada-pki "${KARMADA_DATA}/pki" \
    --etcd-data "${KARMADA_ETCD_DATA:-/var/lib/karmada-etcd}"
fi
hubctl -n karmada-system wait --for=condition=Available deployment --all --timeout=300s

# The host's way in: a port-forward, restarted if it drops, and a kubeconfig that uses it.
pid_file="${KARMADA_WORK}/port-forward.pid"
# Stop the previous loop and its kubectl: killing the loop alone orphans the port-forward, which
# keeps the port. Its children are listed first, while the loop is still their parent.
if [[ -f "${pid_file}" ]]; then
  loop="$(cat "${pid_file}")"; kids="$(pgrep -P "${loop}" || true)"
  kill "${loop}" 2>/dev/null || true
  # shellcheck disable=SC2086 # one pid per word
  [[ -z "${kids}" ]] || kill ${kids} 2>/dev/null || true
fi
( while true; do
    kubectl --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}" -n karmada-system \
      port-forward svc/karmada-apiserver "${KARMADA_LOCAL_PORT}:5443" >/dev/null 2>&1
    sleep 1
  done ) &
echo $! >"${pid_file}"
sed -E "s#server: https://[^ ]+#server: https://127.0.0.1:${KARMADA_LOCAL_PORT}#" "${KARMADA_DATA}/karmada-apiserver.config" >"${KARMADA_KUBECONFIG}"
for _ in $(seq 1 30); do kctl get --raw /readyz >/dev/null 2>&1 && break; sleep 1; done
kctl get --raw /readyz >/dev/null
# Our platform kinds must exist on karmada-apiserver for their templates to be stored; members
# install their own through the spoke chart.
kctl apply --server-side --force-conflicts -f "${CHART_DIR}/crds/" >/dev/null

log "2/4: the hub operator's Karmada identity and connection (Secret ${KARMADA_SECRET})"
# Not the admin kubeconfig: a ServiceAccount on karmada-apiserver with only what delivery needs
# (config/karmada/operator-rbac.yaml).
kctl apply -f "${ROOT_DIR}/config/karmada/operator-rbac.yaml" >/dev/null
token=""
for _ in $(seq 1 30); do
  token="$(kctl -n karmada-system get secret agentidp-operator-token -o jsonpath='{.data.token}' 2>/dev/null | base64 -d)"
  [[ -n "${token}" ]] && break
  sleep 2
done
[[ -n "${token}" ]] || { echo "karmada-apiserver issued no token for agentidp-operator" >&2; exit 1; }
ca="$(kctl config view --raw --minify --flatten -o jsonpath='{.clusters[0].cluster.certificate-authority-data}')"
operator_kubeconfig() { # SERVER
  cat <<EOF
apiVersion: v1
kind: Config
clusters:
- name: karmada
  cluster: {server: "$1", certificate-authority-data: ${ca}}
users:
- name: agentidp-operator
  user: {token: ${token}}
contexts:
- name: karmada
  context: {cluster: karmada, user: agentidp-operator}
current-context: karmada
EOF
}
# Check the identity is as narrow as intended, from the host through the port-forward.
probe="$(mktemp)"
operator_kubeconfig "https://127.0.0.1:${KARMADA_LOCAL_PORT}" >"${probe}"
for allowed in "create propagationpolicies.policy.karmada.io -n agentidp-probe" "get clusters.cluster.karmada.io" \
  "patch managedagents.platform.agentidp.io -n agentidp-probe" "get resourcebindings.work.karmada.io -n agentidp-probe"; do
  # shellcheck disable=SC2086 # the verb and resource are separate words
  [[ "$(kubectl --kubeconfig "${probe}" auth can-i ${allowed})" == "yes" ]] || { echo "agentidp-operator cannot ${allowed}" >&2; rm -f "${probe}"; exit 1; }
done
for denied in "delete clusters.cluster.karmada.io" "get secrets -n karmada-cluster" "create works.work.karmada.io -n karmada-es-x" \
  "create clusterroles.rbac.authorization.k8s.io"; do
  # shellcheck disable=SC2086
  if [[ "$(kubectl --kubeconfig "${probe}" auth can-i ${denied} 2>/dev/null)" == "yes" ]]; then
    echo "agentidp-operator can ${denied}: its role is wider than config/karmada/operator-rbac.yaml means" >&2; rm -f "${probe}"; exit 1
  fi
done
rm -f "${probe}"
# In-cluster, the operator reaches karmada-apiserver by its Service, which the certificate names.
in_cluster="$(mktemp)"
operator_kubeconfig "https://karmada-apiserver.karmada-system.svc.cluster.local:5443" >"${in_cluster}"
hubctl -n "${AGENTIDP_NAMESPACE}" create secret generic "${KARMADA_SECRET}" --from-file=kubeconfig="${in_cluster}" \
  --dry-run=client -o yaml | hubctl apply -f - >/dev/null
rm -f "${in_cluster}"
# Keep the release's own values, take the chart's defaults, and set the one value (not
# --reuse-values: it drops chart defaults added since the release was installed).
values="$(mktemp)"
helm get values agentidp --kubeconfig "${FLEET_KUBECONFIG}" --kube-context "${HUB_CONTEXT}" -n "${AGENTIDP_NAMESPACE}" -o yaml >"${values}"
helm upgrade agentidp "${CHART_DIR}" --kubeconfig "${FLEET_KUBECONFIG}" --kube-context "${HUB_CONTEXT}" -n "${AGENTIDP_NAMESPACE}" \
  -f "${values}" --set-string "fleet.karmada.kubeconfigSecret=${KARMADA_SECRET}" --wait --timeout 5m >/dev/null
rm -f "${values}"
hubctl -n "${AGENTIDP_NAMESPACE}" rollout status deployment/agentidp-controller-manager --timeout=180s

log "3/4: spokes, registered with Karmada in Pull mode"
for spoke in "${SPOKES[@]}"; do
  IFS=: read -r name jurisdiction region tenant <<<"${spoke}"
  prepare_spoke "${name}"
  register_member "${name}" "${region}"

  log "${name}: FleetCluster (${jurisdiction}/${region}${tenant:+, reserved for ${tenant}})"
  uid="$(kctl get cluster "${name}" -o jsonpath='{.metadata.uid}')"
  # The backend is immutable: a record of this name left by the OCM lane is replaced.
  if [[ "$(hubctl get fleetcluster "${name}" -o jsonpath='{.spec.backend.karmada.uid}' 2>/dev/null)" != "${uid}" ]]; then
    hubctl delete fleetcluster "${name}" --ignore-not-found --wait=true --timeout=120s >/dev/null
  fi
  # The FleetCluster webhook refuses a reservation for a Tenant that does not exist.
  [[ -z "${tenant}" ]] || hubctl get tenant "${tenant}" >/dev/null 2>&1 || \
    printf 'apiVersion: platform.agentidp.io/v1beta1\nkind: Tenant\nmetadata: {name: %s}\nspec: {isolationMode: cluster}\n' "${tenant}" | hubctl apply -f - >/dev/null
  cat <<EOF | hubctl apply -f -
apiVersion: platform.agentidp.io/v1beta1
kind: FleetCluster
metadata:
  name: ${name}
spec:
  backend: {karmada: {cluster: ${name}, uid: ${uid}}}
  jurisdiction: ${jurisdiction}
  region: ${region}
  operator: Platform
${tenant:+  tenant: ${tenant}}
EOF
done

log "4/4: waiting for every FleetCluster to be Ready"
for spoke in "${SPOKES[@]}"; do
  IFS=: read -r name _ _ tenant <<<"${spoke}"
  [[ -n "${tenant}" ]] && continue # Ready once its tenant exists (M23b creates it)
  hubctl wait --for=condition=Ready "fleetcluster/${name}" --timeout=180s
done
log "Karmada fleet ready — kubeconfig ${FLEET_KUBECONFIG}, Karmada ${KARMADA_KUBECONFIG} (port-forward pid $(cat "${pid_file}"))"
