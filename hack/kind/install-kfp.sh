#!/usr/bin/env bash
# Kubeflow Pipelines, standalone, beside the platform's Argo Workflows, for ModelBuilds on a
# kubeflow-pipelines PipelineClass (docs/guides/pipeline-classes.md). Its cluster-scoped resources
# and env/platform-agnostic at KFP_VERSION. Run by bootstrap with WITH_KFP=1, after the chart (it
# copies the model store's Secret from the pipelines namespace); on its own:
#
#   KUBECONFIG=<cluster> hack/kind/install-kfp.sh
#
# What it changes from Kubeflow's manifests:
# - every argoproj.io CRD is dropped: Kubeflow ships minimal ones that would replace the platform's
#   full CRDs. Its own Argo (a namespaced workflow-controller in kubeflow) runs on the platform's,
#   which is why ARGO_WORKFLOWS_VERSION is the version Kubeflow tests. The platform's controller
#   needs an instanceID (bootstrap sets agentidp) or it would also run Kubeflow's Workflows;
# - the kubeflow namespace is labelled for Kueue, and the operator's tenant LocalQueues are made
#   there, so a build's executor pods are admitted against its tenant's quota;
# - standalone Kubeflow Pipelines has no authentication, and neither have its MySQL and ML Metadata:
#   a NetworkPolicy admits to them only Kubeflow's own pods and the operator;
# - the model store's Secret is copied into kubeflow, where the build's steps read it;
# - on arm64 nodes, the images Kubeflow publishes for amd64 only (at 2.18.0: the metadata writer)
#   are pinned to their amd64 manifest, which runs under emulation (Docker Desktop's, on kind), as
#   ML Metadata's single amd64 manifest already does. That needs docker beside kubectl.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
source "${ROOT_DIR}/hack/versions.env"
NS=kubeflow
OPERATOR_NS="${AGENTIDP_NAMESPACE:-agentidp-system}"
PIPELINES_NS="${PIPELINES_NAMESPACE:-agentidp-pipelines}"
STORE_SECRET="${OBJECT_STORE_SECRET:-agentidp-object-store}"
base="github.com/kubeflow/pipelines/manifests/kustomize"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT

# kustomize's remote fetch fails now and then: try three times.
render() {
  local i
  for i in 1 2 3; do
    kubectl kustomize "${base}/$1?ref=${KFP_VERSION}" > "${WORK}/$2.yaml" && return 0
    sleep 5
  done
  echo "could not render ${base}/$1 at ${KFP_VERSION}" >&2
  return 1
}
render cluster-scoped-resources cluster
render env/platform-agnostic agnostic
swaps=()
if kubectl get nodes -o jsonpath='{.items[*].status.nodeInfo.architecture}' | grep -qw arm64; then
  for img in "ghcr.io/kubeflow/kfp-metadata-writer:${KFP_VERSION}"; do
    digest="$(docker buildx imagetools inspect "${img}" --raw | python3 -c '
import json, sys
m = json.load(sys.stdin).get("manifests", [])
arm = [x for x in m if x["platform"].get("architecture") == "arm64"]
amd = [x["digest"] for x in m if x["platform"].get("architecture") == "amd64"]
print("" if arm or not amd else amd[0])')"
    [[ -n "${digest}" ]] && swaps+=("${img}=${img%:*}@${digest}")
  done
fi
python3 "${ROOT_DIR}/hack/kind/kfp-filter.py" "${WORK}" ${swaps[@]+"${swaps[@]}"}

kubectl apply --server-side --force-conflicts -f "${WORK}/kfp-cluster.yaml" >/dev/null
kubectl wait --for=condition=Established --timeout=120s \
  crd/scheduledworkflows.kubeflow.org crd/viewers.kubeflow.org crd/applications.app.k8s.io
kubectl apply --server-side --force-conflicts -f "${WORK}/kfp.yaml" >/dev/null

kubectl -n "${PIPELINES_NS}" get secret "${STORE_SECRET}" -o json | python3 -c '
import json, sys
s = json.load(sys.stdin)
print(json.dumps({"apiVersion": "v1", "kind": "Secret", "type": s.get("type", "Opaque"),
                  "metadata": {"name": s["metadata"]["name"], "namespace": sys.argv[1]},
                  "data": s["data"]}))' "${NS}" | kubectl apply -f - >/dev/null

kubectl apply -f - >/dev/null <<YAML
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: agentidp-kubeflow-pipelines-api
  namespace: ${NS}
spec:
  # The API server, its UI and visualization server, MySQL and ML Metadata: Kubeflow's own pods
  # (seaweedfs keeps Kubeflow's policy; cache-server is the API server's webhook).
  podSelector:
    matchExpressions:
    - {key: application-crd-id, operator: In, values: [kubeflow-pipelines]}
    - {key: app, operator: NotIn, values: [cache-server, seaweedfs]}
  policyTypes: [Ingress]
  ingress:
  - from:
    - podSelector: {}
    - namespaceSelector:
        matchLabels: {kubernetes.io/metadata.name: ${OPERATOR_NS}}
      podSelector:
        matchLabels: {control-plane: controller-manager}
YAML

kubectl -n "${NS}" wait --for=condition=Available --timeout=900s deployment --all
kubectl -n "${NS}" get deployment
