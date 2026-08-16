#!/usr/bin/env bash
# hack/kind/bootstrap.sh — stands up the full dev/e2e kind cluster for Agent-IDP.
#
# Every step below was run and verified manually against a real cluster while building M4
# (kind v0.32, kagent v0.9.12, Cilium 1.19.6, Aug 2026) before being captured here — this is
# not a blind translation of the design doc, it's the exact sequence that was proven to
# work, including the fixes for problems only visible against a live cluster (kagent's own
# ClusterRole/RBAC needs, the demo-agent cleanup, etc.).
#
# Scope: grows with the milestones, not ahead of them (see the M0 design note in
# hack/kind/kind.yaml: vendoring/installing an upstream before any code exercises it can't
# be verified as correct or complete). M4 added Cilium, cert-manager, kagent, mockllm,
# harness-echo, our operator; M5 added agent-sandbox + the shared "pool-standard" warm pool;
# M7 adds LiteLLM + its dedicated Postgres; M6 adds the guardian image (sidecar shim, injected
# per-ManagedAgent by SandboxReconciler — no separate manifest, just the image + env var).
# M8 (KubeRay), M10a (Argo + MinIO) extend this script further when those milestones land.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck disable=SC1091
source "${ROOT_DIR}/hack/versions.env"

CLUSTER_NAME="${CLUSTER_NAME:-agentidp}"
KAGENT_NAMESPACE="kagent"
AGENTIDP_NAMESPACE="agentidp-system"

log() { echo "==> $*"; }

log "1/13: kind cluster '${CLUSTER_NAME}' (default CNI disabled; Cilium installed next)"
if ! kind get clusters 2>/dev/null | grep -qx "${CLUSTER_NAME}"; then
  kind create cluster --name "${CLUSTER_NAME}" \
    --config "${ROOT_DIR}/hack/kind/kind-dev.yaml" \
    --image "${KIND_NODE_IMAGE}"
else
  log "cluster already exists, skipping create"
fi

log "2/13: Cilium ${CILIUM_VERSION} (verified: real NetworkPolicy enforcement, unlike kindnet)"
helm repo add cilium https://helm.cilium.io/ >/dev/null 2>&1 || true
helm repo update cilium >/dev/null
helm upgrade --install cilium cilium/cilium --version "${CILIUM_VERSION}" \
  --namespace kube-system \
  --set kubeProxyReplacement=false \
  --set image.pullPolicy=IfNotPresent \
  --set ipam.mode=kubernetes \
  --wait --timeout 5m
kubectl wait --for=condition=Ready nodes --all --timeout=120s

log "3/13: cert-manager ${CERT_MANAGER_VERSION} (our admission webhooks need it)"
kubectl apply -f "https://github.com/cert-manager/cert-manager/releases/download/${CERT_MANAGER_VERSION}/cert-manager.yaml"
kubectl -n cert-manager wait --for=condition=Available --timeout=120s deployment --all

log "4/13: kagent ${KAGENT_VERSION} CRDs + operator (bundled dev Postgres; demo agents disabled)"
helm upgrade --install kagent-crds "oci://ghcr.io/kagent-dev/kagent/helm/kagent-crds" \
  -n "${KAGENT_NAMESPACE}" --create-namespace --version "${KAGENT_VERSION}"
helm upgrade --install kagent "oci://ghcr.io/kagent-dev/kagent/helm/kagent" \
  -n "${KAGENT_NAMESPACE}" --version "${KAGENT_VERSION}" \
  --set providers.openAI.apiKey=dummy-not-used-mockllm-only \
  --set k8s-agent.enabled=false \
  --set kgateway-agent.enabled=false \
  --set istio-agent.enabled=false \
  --set promql-agent.enabled=false \
  --set observability-agent.enabled=false \
  --set argo-rollouts-agent.enabled=false \
  --set helm-agent.enabled=false \
  --set cilium-policy-agent.enabled=false \
  --set cilium-manager-agent.enabled=false \
  --set cilium-debug-agent.enabled=false \
  --wait --timeout 5m

log "5/13: agent-sandbox ${AGENT_SANDBOX_VERSION} (CRDs + controller, self-managed webhook certs — no cert-manager wiring needed)"
kubectl apply -f "https://github.com/kubernetes-sigs/agent-sandbox/releases/download/${AGENT_SANDBOX_VERSION}/sandbox-with-extensions.yaml"
kubectl -n agent-sandbox-system wait --for=condition=Available --timeout=120s deployment --all

log "6/13: mockllm (deterministic OpenAI-compatible test double, no vendor keys)"
kubectl create ns "${AGENTIDP_NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -
docker build -t agentidp/mockllm:dev "${ROOT_DIR}/images/mockllm"
kind load docker-image agentidp/mockllm:dev --name "${CLUSTER_NAME}"
kubectl apply -n "${AGENTIDP_NAMESPACE}" -f "${ROOT_DIR}/hack/kind/manifests/mockllm.yaml"
kubectl -n "${AGENTIDP_NAMESPACE}" wait --for=condition=Available deployment/mockllm --timeout=60s

log "7/13: harness-echo (reference BYO harness image)"
docker build -t agentidp/harness-echo:dev "${ROOT_DIR}/images/harness-echo"
kind load docker-image agentidp/harness-echo:dev --name "${CLUSTER_NAME}"

log "8/13: shared 'pool-standard' SandboxWarmPool (dummy gvisor RuntimeClass -> runc on kind, D10)"
kubectl apply -f "${ROOT_DIR}/hack/kind/manifests/sandbox-pool-standard.yaml"

log "9/13: LiteLLM ${LITELLM_VERSION} + its dedicated Postgres (provider router, M7)"
kubectl apply -n "${AGENTIDP_NAMESPACE}" -f "${ROOT_DIR}/hack/kind/manifests/litellm.yaml"
kubectl -n "${AGENTIDP_NAMESPACE}" rollout status deployment/litellm-postgres --timeout=60s
kubectl -n "${AGENTIDP_NAMESPACE}" rollout status deployment/litellm --timeout=180s

log "10/13: our CRDs"
make -C "${ROOT_DIR}" install

log "11/13: our operator image"
IMG=agentidp/controller:dev
docker build -t "${IMG}" "${ROOT_DIR}"
kind load docker-image "${IMG}" --name "${CLUSTER_NAME}"

log "12/13: guardian image (M6 sidecar shim — Intutic contract, injected into sandboxed harnesses)"
GUARDIAN_IMG=agentidp/guardian:dev
docker build -t "${GUARDIAN_IMG}" -f "${ROOT_DIR}/Dockerfile.guardian" "${ROOT_DIR}"
kind load docker-image "${GUARDIAN_IMG}" --name "${CLUSTER_NAME}"

log "13/13: deploy our operator (points ExternalAPI ModelConfigs at mockllm/LiteLLM for e2e)"
IMG="${IMG}" make -C "${ROOT_DIR}" deploy
kubectl set env deployment/agentidp-controller-manager -n "${AGENTIDP_NAMESPACE}" \
  "TEST_MODEL_BASE_URL_OVERRIDE=http://mockllm.${AGENTIDP_NAMESPACE}.svc.cluster.local:8000/v1" \
  "LITELLM_BASE_URL=http://litellm.${AGENTIDP_NAMESPACE}.svc.cluster.local:4000" \
  "LITELLM_MASTER_KEY=sk-dev-master-key-not-for-prod" \
  "GUARDIAN_IMAGE=${GUARDIAN_IMG}"
# The image tag above is a floating ":dev" tag reused on every rerun — kubectl apply sees
# an unchanged Deployment spec and skips the rollout even though `kind load` just replaced
# the tag's underlying image on every node, so a rerun would otherwise keep the OLD binary
# running (a real gotcha hit while building M5's sandbox adapter). Force a restart so a
# rerun always ends up running what was just built.
kubectl -n "${AGENTIDP_NAMESPACE}" rollout restart deployment/agentidp-controller-manager
kubectl -n "${AGENTIDP_NAMESPACE}" rollout status deployment/agentidp-controller-manager --timeout=120s

log "done. Try: kubectl apply -f ${ROOT_DIR}/config/samples/platform_v1alpha1_managedagent.yaml"
log "NOTE: pick a model name that doesn't collide with a vendor pattern (e.g. \"mockllm\", not \"claude-*\"/\"gpt-*\") — see pkg/kagent/modelconfig_builder.go's GOTCHA note."
