#!/usr/bin/env bash
# Installs kagent 1.0 (KAGENT_V1_VERSION) and the Agent Substrate it requires on the kind cluster
# the ambient kubeconfig points at, in place of hack/kind/bootstrap.sh's kagent 0.10.x step —
# bootstrap.sh calls this when KAGENT_API_VERSION=v1alpha3. The steps are kagent's own
# scripts/setup-cluster/setup-cluster.sh and .github/workflows/ci.yaml at the alpha2 tag,
# minus their local image builds: everything here runs published images.
#
# What Substrate needs before kagent's controller can start (the order matters — every
# substrate workload mounts secrets the kubectl-ate steps mint):
#   1. substrate-crds + substrate charts in ate-system, with a credential policy per atespace
#      (= Kubernetes namespace) that may host agents — the test namespaces are listed here;
#   2. four CA pools and one JWT pool (kubectl-ate admin make-*-pool);
#   3. the actor-identity CA cert Secret and the ate-api authentication ConfigMap;
#   4. kagent with controller.substrate.* pointed at ate-system and a gVisor WorkerPool.
#
# Prints the digest-pinned golang-adk image (KAGENT_ADK_IMAGE) as its last line; bootstrap.sh
# feeds it to the chart. Idempotent: reruns upgrade in place.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck disable=SC1091
source "${ROOT_DIR}/hack/versions.env"
KAGENT_NAMESPACE="${KAGENT_NAMESPACE:-kagent}"
# Target cluster: KUBE_CONTEXT in the kubeconfig KUBECONFIG names (the fleet lanes install
# Substrate on spokes this way); both default to the ambient ones. Every kubectl, helm and
# kubectl-ate call below passes the context explicitly, so the ambient context is read once, here.
CONTEXT="${KUBE_CONTEXT:-$(kubectl config current-context)}"
kc() { kubectl --context "${CONTEXT}" "$@"; }
hc() { helm --kube-context "${CONTEXT}" "$@"; }
# chart <oci repository> <chart> <version> prints the chart reference and its version flag: the
# OCI chart, or — when CHARTS_DIR is set — <CHARTS_DIR>/<chart>-<version>.tgz, for installs where
# the host's registry client cannot run (air-gapped, or Docker Desktop's credential helper stalled,
# which also blocks helm's OCI pulls).
chart() {
  if [ -n "${CHARTS_DIR:-}" ]; then
    echo "${CHARTS_DIR}/$2-$3.tgz"
  else
    echo "oci://$1/$2 --version $3"
  fi
}
# Namespaces whose agents kagent may run: Substrate resolves an AgentTemplate's Secrets and
# WorkerPool in the template's own namespace and refuses namespaces outside its policy.
# Only kagent's own namespace is admitted at install time: every agent namespace is onboarded
# by the operator's Workspace reconciler (WorkerPool + credential-policy entry), not by hand.
AGENT_NAMESPACES="${AGENT_NAMESPACES:-kagent}"
READY_TIMEOUT="${READY_TIMEOUT:-300s}"

log() { echo "==> kagent-v1: $*"; }

log "kubectl-ate v${SUBSTRATE_VERSION}"
OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
HOSTARCH="$(uname -m)"; [ "${HOSTARCH}" = "x86_64" ] && HOSTARCH=amd64; [ "${HOSTARCH}" = "aarch64" ] && HOSTARCH=arm64
ATE="${ROOT_DIR}/bin/kubectl-ate-v${SUBSTRATE_VERSION}"
if [ ! -x "${ATE}" ]; then
  mkdir -p "${ROOT_DIR}/bin"
  curl -fsSL -o "${ATE}" "https://github.com/kagent-dev/substrate/releases/download/v${SUBSTRATE_VERSION}/kubectl-ate-${OS}-${HOSTARCH}"
  chmod +x "${ATE}"
fi

log "Substrate ${SUBSTRATE_VERSION} (ate-system)"
hc upgrade --install substrate-crds $(chart ghcr.io/kagent-dev/substrate/helm substrate-crds "${SUBSTRATE_VERSION}") \
  --namespace ate-system --create-namespace
policy_args=()
i=0
for ns in ${AGENT_NAMESPACES}; do
  policy_args+=(--set "credentialProvider.namespacePolicies[${i}].atespace=${ns}"
    --set "credentialProvider.namespacePolicies[${i}].allowedNamespaces[0]=${ns}")
  i=$((i + 1))
done
# ATELET_LOCAL_REGISTRY (kind lanes: kind-registry:5000) is the in-cluster address of the
# registry the host pushes to as localhost:5001; atelet pulls byo Harness images itself and
# rewrites localhost:5001 references to it, as kagent's own kind setup does.
if [ -n "${ATELET_LOCAL_REGISTRY:-}" ]; then
  policy_args+=(--set-string "atelet.extraArgs[0]=--localhost-registry-replacement=${ATELET_LOCAL_REGISTRY}")
fi
hc upgrade --install substrate $(chart ghcr.io/kagent-dev/substrate/helm substrate "${SUBSTRATE_VERSION}") \
  --namespace ate-system \
  --set-string 'ateApi.extraArgs[0]=--template-resync-interval=250ms' \
  "${policy_args[@]}"

log "CA and JWT pools"
kc create namespace podcertificate-controller-system --dry-run=client -o yaml | kc apply -f -
"${ATE}" --context "${CONTEXT}" admin make-ca-pool  --ca-id=1 --name=service-dns-ca-pool  --secret-namespace=podcertificate-controller-system || true
"${ATE}" --context "${CONTEXT}" admin make-ca-pool  --ca-id=1 --name=pod-identity-ca-pool --secret-namespace=podcertificate-controller-system || true
"${ATE}" --context "${CONTEXT}" admin make-jwt-pool --key-id=1 --name=actor-id-jwt-pool   --secret-namespace=ate-system || true
"${ATE}" --context "${CONTEXT}" admin make-ca-pool  --ca-id=1 --name=actor-id-ca-pool     --secret-namespace=ate-system || true
"${ATE}" --context "${CONTEXT}" admin make-ca-pool  --ca-id=1 --name=egress-mitm-ca-pool  --secret-namespace=ate-system --key-type=ECDSAP256 || true
# kubectl-ate returns before the Secret is readable (their own script notes this).
for _ in $(seq 1 60); do
  kc get secret actor-id-ca-pool -n ate-system >/dev/null 2>&1 && break
  sleep 2
done

log "actor identity CA cert + ate-api authentication"
actor_id_ca_root="$(kc get secret actor-id-ca-pool -n ate-system -o jsonpath='{.data.pool}' \
  | base64 --decode | jq -r '.CAs[0].RootCertificateDER' | base64 --decode | openssl x509 -inform der -outform pem)"
kc create secret generic actor-id-ca-certs -n ate-system \
  --from-literal=ca.crt="${actor_id_ca_root}" --dry-run=client -o yaml | kc apply -f -
k8s_issuer="$(kc get --raw /.well-known/openid-configuration | jq -r '.issuer')"
kc create configmap ate-api-authentication -n ate-system \
  --from-literal=authentication.yaml="$(cat <<EOF
actorIdentityJWTProvider: kubernetes
jwtProviders:
- name: kubernetes
  issuer: ${k8s_issuer}
  audiences: [api.ate-system.svc]
  certificateAuthorityFile: /var/run/secrets/kubernetes.io/serviceaccount/ca.crt
  discoveryTokenFile: /var/run/secrets/kubernetes.io/serviceaccount/token
EOF
)" --dry-run=client -o yaml | kc apply -f -
hc upgrade substrate $(chart ghcr.io/kagent-dev/substrate/helm substrate "${SUBSTRATE_VERSION}") \
  --namespace ate-system --reuse-values --wait --timeout "${READY_TIMEOUT}"

log "kagent ${KAGENT_V1_VERSION} (CRDs + controller, UI scaled to 0, tools disabled, gVisor WorkerPool)"
hc upgrade --install kagent-crds $(chart ghcr.io/kagent-dev/kagent/helm kagent-crds "${KAGENT_V1_VERSION}") \
  -n "${KAGENT_NAMESPACE}" --create-namespace
hc upgrade --install kagent $(chart ghcr.io/kagent-dev/kagent/helm kagent "${KAGENT_V1_VERSION}") \
  -n "${KAGENT_NAMESPACE}" \
  --set providers.openAI.apiKey=dummy-not-used-mockllm-only \
  --set ui.replicas=0 \
  --set kagent-tools.enabled=false \
  --set grafana-mcp.enabled=false \
  --set kmcp.enabled=false \
  --set controller.substrate.enabled=true \
  --set controller.substrate.ateApiEndpoint=dns:///api.ate-system.svc:443 \
  --set controller.substrate.atenetRouterURL=http://atenet-router.ate-system.svc:80 \
  --set controller.substrate.defaultWorkerPool.name=kagent-default \
  --set substrateWorkerPool.create=true \
  --set substrateWorkerPool.replicas="${KAGENT_WORKER_REPLICAS:-1}" \
  --set-string substrateWorkerPool.workerImage="ghcr.io/kagent-dev/substrate/ateom-gvisor:v${SUBSTRATE_VERSION}" \
  --set controller.grpc.reflection=true \
  --wait --timeout "${READY_TIMEOUT}"

# A caller that already knows the digest-pinned image (another cluster installed at the same
# KAGENT_V1_VERSION) passes it as KAGENT_ADK_IMAGE; resolving it goes through the Docker CLI's
# credential store, which can stall for minutes on Docker Desktop.
if [ -n "${KAGENT_ADK_IMAGE:-}" ]; then
  echo "KAGENT_ADK_IMAGE=${KAGENT_ADK_IMAGE}"
  exit 0
fi
log "resolving kagent's golang-adk digest (the Harness CRD requires a digest-pinned image)"
digest="$(docker buildx imagetools inspect "ghcr.io/kagent-dev/kagent/golang-adk:${KAGENT_V1_VERSION}" | awk '/^Digest:/{print $2; exit}')"
[ -n "${digest}" ] || { echo "could not resolve the golang-adk digest" >&2; exit 1; }
echo "KAGENT_ADK_IMAGE=ghcr.io/kagent-dev/kagent/golang-adk@${digest}"
