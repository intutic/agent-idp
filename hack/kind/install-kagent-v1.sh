#!/usr/bin/env bash
# Installs kagent 1.0 (KAGENT_V1_VERSION) and the Agent Substrate it requires on the kind cluster
# the ambient kubeconfig points at: hack/kind/bootstrap.sh's kagent step.
#
# From kagent 1.0.0-alpha16 (Substrate 0.6), installing is kagent's own CLI: `kagent install`
# creates every CA and JWT pool, the actor-identity CA certs and the ate-api authentication config,
# installs Substrate's certificate controller (substrate-podcert), its CRDs and application chart,
# prepares the bundled PostgreSQL both use (with client certificates), then kagent's CRDs and
# chart. Doing those steps by hand, as this script did for 0.2.0-beta5, would track a moving
# installer. This script fetches the pinned CLI (checksum-verified) and gives it this platform's
# values:
#   - Substrate: a credential-provider policy entry per atespace that may host agents, the kind
#     registry rewrite for byo images, and a fast ActorTemplate resync;
#   - kagent: the UI and the bundled tool server off, the WorkerPool's replicas, gRPC reflection
#     on, and the runtime's built-in bash and file-search tools off (on by default from
#     1.0.0-alpha17): a Declarative agent gets the tools its ToolBindings grant, nothing else.
#
# Prints the digest-pinned golang-adk image (KAGENT_ADK_IMAGE) as its last line; bootstrap.sh
# feeds it to the chart. Idempotent: `kagent install` upgrades the releases in place.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck disable=SC1091
source "${ROOT_DIR}/hack/versions.env"
KAGENT_NAMESPACE="${KAGENT_NAMESPACE:-kagent}"
OPERATOR_SPIFFE_ID="${OPERATOR_SPIFFE_ID:-spiffe://cluster.local/ns/agentidp-system/sa/agentidp-controller-manager}"
# Target cluster: KUBE_CONTEXT in the kubeconfig KUBECONFIG names (the fleet lanes install
# Substrate on spokes this way); both default to the ambient ones. The CLI reads a kubeconfig's
# current context, so it gets a one-context copy of this one.
CONTEXT="${KUBE_CONTEXT:-$(kubectl config current-context)}"
# Namespaces whose agents kagent may run: Substrate resolves an Agent's Secrets and WorkerPool in
# its own namespace and refuses namespaces outside its credential policy. Only kagent's own is
# admitted at install time; the operator's Workspace reconciler onboards every agent namespace.
AGENT_NAMESPACES="${AGENT_NAMESPACES:-kagent}"
READY_TIMEOUT="${READY_TIMEOUT:-300s}"

log() { echo "==> kagent-v1: $*"; }

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
HOSTARCH="$(uname -m)"; [ "${HOSTARCH}" = "x86_64" ] && HOSTARCH=amd64; [ "${HOSTARCH}" = "aarch64" ] && HOSTARCH=arm64
CLI="${ROOT_DIR}/bin/kagent-v${KAGENT_V1_VERSION}"
if [ ! -x "${CLI}" ]; then
  log "kagent CLI v${KAGENT_V1_VERSION}"
  mkdir -p "${ROOT_DIR}/bin"
  base="https://github.com/kagent-dev/kagent/releases/download/v${KAGENT_V1_VERSION}/kagent-${OS}-${HOSTARCH}"
  curl -fsSL -o "${CLI}.download" "${base}"
  want="$(curl -fsSL "${base}.sha256" | awk '{print $1}')"
  got="$(shasum -a 256 "${CLI}.download" | awk '{print $1}')"
  if [ -z "${want}" ] || [ "${got}" != "${want}" ]; then
    rm -f "${CLI}.download"
    echo "kagent CLI v${KAGENT_V1_VERSION}: sha256 ${got}, want ${want}" >&2
    exit 1
  fi
  chmod +x "${CLI}.download"
  mv "${CLI}.download" "${CLI}"
fi

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT
kubectl config view --minify --flatten --context "${CONTEXT}" >"${WORK}/kubeconfig"

{
  echo 'credentialProvider:'
  echo '  namespacePolicies:'
  for ns in ${AGENT_NAMESPACES}; do
    echo "  - {atespace: ${ns}, allowedNamespaces: [${ns}]}"
  done
  # ATELET_LOCAL_REGISTRY (kind lanes: kind-registry:5000) is the in-cluster address of the
  # registry the host pushes to as localhost:5001. atelet pulls byo Harness images itself and
  # rewrites localhost:5001 references to it, as kagent's own kind setup does.
  if [ -n "${ATELET_LOCAL_REGISTRY:-}" ]; then
    echo 'atelet:'
    echo "  extraArgs: [--localhost-registry-replacement=${ATELET_LOCAL_REGISTRY}]"
  elif [ "$(kubectl --context "${CONTEXT}" get nodes -o jsonpath='{.items[0].metadata.labels.cloud\.google\.com/gke-nodepool}' 2>/dev/null)" != "" ]; then
    # GKE: atelet pulls actor images itself; the node's kubelet credential provider lets it pull
    # from the project's private Artifact Registry as the kubelet does (found live 2026-11-12:
    # anonymous pulls were DENIED and every golden snapshot crashed).
    echo 'atelet:'
    echo '  imageCredentialProviderConfig: /etc/srv/kubernetes/cri_auth_config.yaml'
    echo '  imageCredentialProviderBinDir: /home/kubernetes/bin'
  fi
  echo 'ateApi:'
  echo '  extraArgs: [--template-resync-interval=250ms]'
  # The operator (OPERATOR_SPIFFE_ID) owns sandbox services' atespaces, templates and actors, and
  # relays their servers' requests to the router (M54). kagent's installer writes its own entries
  # first and these values after; Helm replaces lists, so kagent's are restated.
  kagent_id="spiffe://cluster.local/ns/${KAGENT_NAMESPACE}/sa/kagent-controller"
  echo '  authorization:'
  echo "    bootstrapOwners: [\"${kagent_id}\", \"system:serviceaccount:ate-system:ate-client\", \"${OPERATOR_SPIFFE_ID}\"]"
  echo 'atenetRouter:'
  echo "  ingressAllowedSPIFFEIDs: [\"${kagent_id}\", \"${OPERATOR_SPIFFE_ID}\"]"
} >"${WORK}/substrate-values.yaml"
cat >"${WORK}/kagent-values.yaml" <<EOF
ui: {replicas: 0}
kagent-tools: {enabled: false}
substrateWorkerPool: {replicas: ${KAGENT_WORKER_REPLICAS:-1}}
config:
  server: {grpcReflection: true}
  runtimeDefaults:
    builtinTools: {disableBash: true, disableFileSearch: true}
EOF
cat >"${WORK}/config.yaml" <<EOF
connection:
  namespace: ${KAGENT_NAMESPACE}
install:
  defaultModelProvider: OpenAI
  kagent: {valuesFiles: [kagent-values.yaml]}
  substrate: {valuesFiles: [substrate-values.yaml]}
EOF

log "kagent ${KAGENT_V1_VERSION} with Substrate (kagent install)"
# The default provider's key is required by the CLI, and unused: this platform renders its own
# ModelConfigs, every one pointed at its LiteLLM.
KUBECONFIG="${WORK}/kubeconfig" OPENAI_API_KEY=dummy-not-used-mockllm-only "${CLI}" --config "${WORK}/config.yaml" install
kubectl --context "${CONTEXT}" -n "${KAGENT_NAMESPACE}" wait --for=condition=Available deployment --all --timeout="${READY_TIMEOUT}"

# A caller that already knows the digest-pinned image (another cluster installed at the same
# KAGENT_V1_VERSION) passes it as KAGENT_ADK_IMAGE; resolving it goes through the Docker CLI's
# credential store, which can stall for minutes on Docker Desktop.
if [ -n "${KAGENT_ADK_IMAGE:-}" ]; then
  echo "KAGENT_ADK_IMAGE=${KAGENT_ADK_IMAGE}"
  exit 0
fi
log "resolving kagent's golang-adk digest (the Harness CRD requires a digest-pinned image)"
# awk reads to the end: one that exits at its match closes the pipe, and under pipefail the
# docker CLI's broken-pipe exit then failed the script now and then (a fleet spoke, 2026-11-29).
digest="$(docker buildx imagetools inspect "ghcr.io/kagent-dev/kagent/golang-adk:${KAGENT_V1_VERSION}" | awk '/^Digest:/ && !d {d = $2} END {print d}')"
[ -n "${digest}" ] || { echo "could not resolve the golang-adk digest" >&2; exit 1; }
echo "KAGENT_ADK_IMAGE=ghcr.io/kagent-dev/kagent/golang-adk@${digest}"
