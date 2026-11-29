#!/usr/bin/env bash
# MultiKueue on a fleet lane (M23j, docs/guides/pipeline-classes.md): the hub's Kueue becomes a
# MultiKueue manager and the lane's EU and US spokes its workers, so a build on a multiKueue kueue-job
# PipelineClass runs on whichever spoke admits it and publishes to the hub's object store. Run after
# hack/fleet/bootstrap-fleet.sh (make fleet-up) or hack/fleet/bootstrap-fleet-karmada.sh
# (make fleet-up-karmada), with the fleet kubeconfig it wrote.
#
#   hack/fleet/setup-multikueue.sh
#
#   FLEET_BACKEND=ocm|karmada        how the operator sends each tenant's queues to the workers
#                                    (an OCM ManifestWork, or templates on the Karmada control plane)
#   MULTIKUEUE_WORKERS="agentidp-spoke-eu agentidp-spoke-us"   the spokes that run builds
#   WORKER_CPU=4 WORKER_MEMORY=8Gi    each worker's build quota (its ClusterQueue agentidp-builds)
#   MULTIKUEUE_IMAGES="openrl-server openrl-tiny-loop model-onboard"   images loaded into each worker
#                                    (an openrl build's server, loop and export, M23j)
#
# Per worker: Kueue at KUEUE_VERSION, a ResourceFlavor and the ClusterQueue agentidp-builds, on OCM
# its work agent allowed LocalQueues (the operator sends each tenant's), the ServiceAccount the
# manager acts as (Kueue's documented MultiKueue role), the object store's Secret in the builds'
# namespace, and the build images. On Karmada, Kueue's LocalQueue CRD on karmada-apiserver, so the
# operator can store each tenant's LocalQueue template there. On the hub: each worker's kubeconfig Secret (its API server on the
# kind network, as Kueue's own kind setup does), its MultiKueueCluster, the MultiKueueConfig and
# AdmissionCheck agentidp-fleet, MinIO on a NodePort the workers reach, and the operator told it is a
# manager (kueue.multiKueue.admissionCheck), which then makes every tenant's queues on both sides.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
source "${ROOT_DIR}/hack/versions.env"
HUB_CONTEXT="kind-${HUB_CLUSTER:-agentidp}"
FLEET_KUBECONFIG="${FLEET_KUBECONFIG:-${TMPDIR:-/tmp}/agentidp-fleet.kubeconfig}"
AGENTIDP_NAMESPACE="agentidp-system"
BUILDS_NAMESPACE="${BUILDS_NAMESPACE:-agentidp-pipelines}"
CHECK="${MULTIKUEUE_CHECK:-agentidp-fleet}"
MINIO_NODE_PORT="${MINIO_NODE_PORT:-30900}"
read -r -a WORKERS <<<"${MULTIKUEUE_WORKERS:-agentidp-spoke-eu agentidp-spoke-us}"
read -r -a IMAGES <<<"${MULTIKUEUE_IMAGES-openrl-server openrl-tiny-loop model-onboard}"
FLEET_BACKEND="${FLEET_BACKEND:-ocm}"
KARMADA_KUBECONFIG="${KARMADA_KUBECONFIG:-${KARMADA_DATA:-${TMPDIR:-/tmp}/agentidp-karmada}/karmada-apiserver.host.config}"
case "${FLEET_BACKEND}" in
ocm | karmada) ;;
*) echo "FLEET_BACKEND is ocm or karmada, not ${FLEET_BACKEND}" >&2; exit 1 ;;
esac
WORKER_CPU="${WORKER_CPU:-4}"
WORKER_MEMORY="${WORKER_MEMORY:-8Gi}"
CHART_DIR="${ROOT_DIR}/charts/agent-idp"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT

log() { printf '\n==> %s\n' "$*"; }
hubctl() { kubectl --kubeconfig "${FLEET_KUBECONFIG}" --context "${HUB_CONTEXT}" "$@"; }

curl -fsSL --retry 5 -o "${WORK}/kueue.yaml" "https://github.com/kubernetes-sigs/kueue/releases/download/${KUEUE_VERSION}/manifests.yaml"
# Until Kueue's webhook answers: a server-side dry run of a ResourceFlavor goes through it. Its
# endpoints are listed before it listens (connection refused on a spoke, 2026-11-29).
wait_webhook() {
  local ctl="$1"
  "${ctl}" -n kueue-system wait --for=condition=Available --timeout=300s deployment --all
  for _ in $(seq 90); do
    printf 'apiVersion: kueue.x-k8s.io/v1beta2\nkind: ResourceFlavor\nmetadata: {name: agentidp-webhook-probe}\n' |
      "${ctl}" apply --dry-run=server -f - >/dev/null 2>&1 && return
    sleep 2
  done
  echo "Kueue's webhook does not answer" >&2; exit 1
}

hub_store_secret="$(hubctl -n "${AGENTIDP_NAMESPACE}" get secret agentidp-object-store -o json)"
# The NodePort keeps the client's address (externalTrafficPolicy Local) so MinIO's ipBlock admits
# the workers; only MinIO's own node answers then. A kind node's name is its address on the network.
minio_node="$(hubctl -n "${AGENTIDP_NAMESPACE}" get pods -l app=minio -o jsonpath='{.items[0].spec.nodeName}')"
[ -n "${minio_node}" ] || { echo "no MinIO pod on the hub" >&2; exit 1; }
store_endpoint="http://${minio_node}:${MINIO_NODE_PORT}"
clusters=()
for name in "${WORKERS[@]}"; do
  ctx="kind-${name}"
  workerctl() { kubectl --kubeconfig "${FLEET_KUBECONFIG}" --context "${ctx}" "$@"; }
  log "${name}: Kueue ${KUEUE_VERSION}, ClusterQueue agentidp-builds (${WORKER_CPU} CPU, ${WORKER_MEMORY})"
  workerctl apply --server-side --force-conflicts -f "${WORK}/kueue.yaml" >/dev/null
  wait_webhook workerctl
  workerctl apply -f - >/dev/null <<EOF
apiVersion: kueue.x-k8s.io/v1beta2
kind: ResourceFlavor
metadata: {name: default-flavor}
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: ClusterQueue
metadata: {name: agentidp-builds}
spec:
  namespaceSelector: {}
  resourceGroups:
  - coveredResources: [cpu, memory, nvidia.com/gpu]
    flavors:
    - name: default-flavor
      resources:
      - {name: cpu, nominalQuota: "${WORKER_CPU}"}
      - {name: memory, nominalQuota: "${WORKER_MEMORY}"}
      - {name: nvidia.com/gpu, nominalQuota: "0"}
EOF

  # OCM's work agent applies each tenant's LocalQueue here (the operator's ManifestWork): it may
  # manage LocalQueues, through the role OCM aggregates into it. (Karmada's agent applies anything.)
  if [[ "${FLEET_BACKEND}" == "ocm" ]]; then
    workerctl apply -f - >/dev/null <<'EOF'
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: open-cluster-management:klusterlet-work:agentidp-kueue
  labels: {open-cluster-management.io/aggregate-to-work: "true"}
rules:
- apiGroups: [kueue.x-k8s.io]
  resources: [localqueues]
  verbs: [get, list, watch, create, update, patch, delete]
EOF
  fi
  for img in "${IMAGES[@]}"; do
    kind load docker-image "${IMG_PREFIX:-ghcr.io/intutic}/${img}:${IMG_TAG:-dev}" --name "${name}" >/dev/null
  done

  log "${name}: the ServiceAccount the MultiKueue manager acts as"
  workerctl apply -f - >/dev/null <<'EOF'
apiVersion: v1
kind: ServiceAccount
metadata: {name: multikueue-sa, namespace: kueue-system}
---
# Kueue's MultiKueue worker role for batch Jobs (site/static/examples/multikueue/create-multikueue-kubeconfig.sh).
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: multikueue-sa-role}
rules:
- apiGroups: [batch]
  resources: [jobs]
  verbs: [create, delete, get, list, watch]
- apiGroups: [batch]
  resources: [jobs/status]
  verbs: [get]
- apiGroups: [""]
  resources: [pods]
  verbs: [create, delete, get, list, watch]
- apiGroups: [""]
  resources: [pods/status]
  verbs: [get]
- apiGroups: [kueue.x-k8s.io]
  resources: [workloads]
  verbs: [create, delete, get, list, watch, update, patch]
- apiGroups: [kueue.x-k8s.io]
  resources: [workloads/status]
  verbs: [get, patch, update]
- apiGroups: [kueue.x-k8s.io]
  resources: [clusterqueues, localqueues]
  verbs: [get, list, watch]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: multikueue-sa-crb}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: multikueue-sa-role}
subjects:
- {kind: ServiceAccount, name: multikueue-sa, namespace: kueue-system}
---
apiVersion: v1
kind: Secret
metadata:
  name: multikueue-sa
  namespace: kueue-system
  annotations: {kubernetes.io/service-account.name: multikueue-sa}
type: kubernetes.io/service-account-token
EOF
  for _ in $(seq 30); do
    [ -n "$(workerctl -n kueue-system get secret multikueue-sa -o jsonpath='{.data.token}')" ] && break
    sleep 2
  done
  [ -n "$(workerctl -n kueue-system get secret multikueue-sa -o jsonpath='{.data.token}')" ] ||
    { echo "${name}: the token controller never filled kueue-system/multikueue-sa" >&2; exit 1; }
  # The worker's API server on the kind network, as the hub's pods reach it (Kueue's kind setup).
  ca="$(workerctl -n kueue-system get secret multikueue-sa -o jsonpath='{.data.ca\.crt}')"
  token_file="$(umask 077 && mktemp -p "${WORK}")"
  workerctl -n kueue-system get secret multikueue-sa -o jsonpath='{.data.token}' | base64 -d > "${token_file}"
  python3 - "${name}" "${ca}" "${token_file}" > "${WORK}/${name}.kubeconfig" <<'PYEOF'
import sys
name, ca, token_file = sys.argv[1], sys.argv[2], sys.argv[3]
token = open(token_file).read().strip()
print(f"""apiVersion: v1
kind: Config
clusters:
- name: {name}
  cluster: {{certificate-authority-data: {ca}, server: "https://{name}-control-plane:6443"}}
users:
- name: multikueue-sa
  user: {{token: {token}}}
contexts:
- name: {name}
  context: {{cluster: {name}, user: multikueue-sa}}
current-context: {name}""")
PYEOF
  hubctl -n kueue-system create secret generic "multikueue-${name}" --from-file=kubeconfig="${WORK}/${name}.kubeconfig" \
    --dry-run=client -o yaml | hubctl apply -f - >/dev/null

  log "${name}: the object store's Secret in ${BUILDS_NAMESPACE}"
  workerctl create namespace "${BUILDS_NAMESPACE}" --dry-run=client -o yaml | workerctl apply -f - >/dev/null
  printf '%s' "${hub_store_secret}" | python3 -c '
import base64,json,sys
s=json.load(sys.stdin)
data=dict(s["data"], endpoint=base64.b64encode(sys.argv[2].encode()).decode())
print(json.dumps({"apiVersion":"v1","kind":"Secret","metadata":{"name":s["metadata"]["name"],"namespace":sys.argv[1]},"type":s.get("type","Opaque"),"data":data}))' "${BUILDS_NAMESPACE}" "${store_endpoint}" |
    workerctl apply -f - >/dev/null
  clusters+=("${name}")
done

# MultiKueue watches, on every worker, each job kind the manager's Kueue integrates, and a worker
# lacking one's CRD never connects (Kueue's default enables MPIJob, Ray, JobSet, AppWrapper, TrainJob,
# LeaderWorkerSet...). The platform queues plain Jobs and Pods (Argo's build pods) only: the hub's
# integrations become those two, the rest of Kueue's config untouched.
log "hub: Kueue integrations batch/job and pod (the job kinds every worker has)"
hubctl -n kueue-system get configmap kueue-manager-config -o json | python3 -c '
import json, sys, yaml
cm = json.load(sys.stdin)
cfg = yaml.safe_load(cm["data"]["controller_manager_config.yaml"])
cfg.setdefault("integrations", {})["frameworks"] = ["batch/job", "pod"]
cm["data"]["controller_manager_config.yaml"] = yaml.safe_dump(cfg, sort_keys=False)
for k in ("resourceVersion", "uid", "creationTimestamp", "managedFields"):
    cm["metadata"].pop(k, None)
print(json.dumps(cm))' | hubctl apply -f - >/dev/null
hubctl -n kueue-system rollout restart deployment/kueue-controller-manager >/dev/null
# rollout status, not condition Available: the old pod stays Available until the new one replaces it.
hubctl -n kueue-system rollout status deployment/kueue-controller-manager --timeout=300s >/dev/null
wait_webhook hubctl

if [[ "${FLEET_BACKEND}" == "karmada" ]]; then
  # The operator stores each tenant's LocalQueue for the workers as a template on the Karmada control
  # plane (its role there allows it, config/karmada/operator-rbac.yaml), which needs the kind served.
  log "karmada-apiserver: Kueue's LocalQueue CRD"
  python3 - "${WORK}/kueue.yaml" > "${WORK}/localqueue-crd.yaml" <<'CRDEOF'
import sys, yaml
for d in yaml.safe_load_all(open(sys.argv[1])):
    if d and d.get("kind") == "CustomResourceDefinition" and d["metadata"]["name"] == "localqueues.kueue.x-k8s.io":
        # The conversion webhook lives in the hub's kueue-system, which karmada-apiserver cannot call.
        d["spec"].pop("conversion", None)
        d["metadata"].pop("annotations", None)
        print(yaml.safe_dump(d))
CRDEOF
  [ -s "${WORK}/localqueue-crd.yaml" ] || { echo "no LocalQueue CRD in Kueue ${KUEUE_VERSION}'s manifests" >&2; exit 1; }
  kubectl --kubeconfig "${KARMADA_KUBECONFIG}" apply --server-side --force-conflicts -f "${WORK}/localqueue-crd.yaml" >/dev/null
fi

log "hub: MultiKueueClusters, MultiKueueConfig and AdmissionCheck ${CHECK}"
{
  for name in "${clusters[@]}"; do
    cat <<EOF
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: MultiKueueCluster
metadata: {name: ${name}}
spec:
  clusterSource:
    kubeConfig: {locationType: Secret, location: multikueue-${name}}
EOF
  done
  cat <<EOF
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: MultiKueueConfig
metadata: {name: ${CHECK}}
spec:
  clusters: [$(IFS=,; echo "${clusters[*]}")]
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: AdmissionCheck
metadata: {name: ${CHECK}}
spec:
  controllerName: kueue.x-k8s.io/multikueue
  parameters: {apiGroup: kueue.x-k8s.io, kind: MultiKueueConfig, name: ${CHECK}}
EOF
} | hubctl apply -f - >/dev/null
hubctl wait --for=condition=Active "admissioncheck.kueue.x-k8s.io/${CHECK}" --timeout=180s

log "hub: MinIO on NodePort ${MINIO_NODE_PORT} for the workers' builds"
hubctl -n "${AGENTIDP_NAMESPACE}" apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Service
metadata: {name: minio-fleet, namespace: ${AGENTIDP_NAMESPACE}}
spec:
  type: NodePort
  externalTrafficPolicy: Local
  selector: {app: minio}
  ports: [{port: 9000, targetPort: 9000, nodePort: ${MINIO_NODE_PORT}}]
EOF
kind_cidr="$(docker network inspect kind -f '{{range .IPAM.Config}}{{if .Subnet}}{{.Subnet}} {{end}}{{end}}' | tr ' ' '\n' | grep -v ':' | head -1)"
[ -n "${kind_cidr}" ] || { echo "no IPv4 subnet on the docker network kind" >&2; exit 1; }

log "hub: the operator as MultiKueue manager (check ${CHECK}); MinIO admits ${kind_cidr}"
helm upgrade agentidp "${CHART_DIR}" --kubeconfig "${FLEET_KUBECONFIG}" --kube-context "${HUB_CONTEXT}" -n "${AGENTIDP_NAMESPACE}" \
  --reuse-values --set-string "kueue.multiKueue.admissionCheck=${CHECK}" --set-string kueue.multiKueue.workerQueue=agentidp-builds \
  --set-json "objectStore.extraClientCIDRs=[\"${kind_cidr}\"]" --wait --timeout 10m >/dev/null
hubctl -n "${AGENTIDP_NAMESPACE}" rollout status deployment/agentidp-controller-manager --timeout=300s
echo "MultiKueue ready: builds on a multiKueue kueue-job class run on ${clusters[*]}; the store is ${store_endpoint} from them (key endpoint of their agentidp-object-store Secret)"
