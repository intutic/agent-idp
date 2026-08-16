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
# per-ManagedAgent by SandboxReconciler — no separate manifest, just the image + env var);
# M10a adds Argo Workflows + the agentidp-pipelines namespace + MinIO (models bucket) + the
# aidp-model-onboarding ClusterWorkflowTemplate (the M10a plan's "stub-image lane"); M8 adds
# the KubeRay operator (RayService CRD + controller — ModelPoolReconciler's RayService mode
# needs the CRD live, and its Standalone mode needs nothing upstream at all, just images);
# M9 adds usage-postgres, the OTel Collector, and cmd/usage-ingest (the metering pipeline —
# LiteLLM's spans flow Collector -> usage-ingest -> usage-postgres); M10b adds the
# aidp-finetune-export-publish ClusterWorkflowTemplate (fine-tune pipeline stub lane).
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck disable=SC1091
source "${ROOT_DIR}/hack/versions.env"

CLUSTER_NAME="${CLUSTER_NAME:-agentidp}"
KAGENT_NAMESPACE="kagent"
AGENTIDP_NAMESPACE="agentidp-system"

log() { echo "==> $*"; }

log "1/20: kind cluster '${CLUSTER_NAME}' (default CNI disabled; Cilium installed next)"
if ! kind get clusters 2>/dev/null | grep -qx "${CLUSTER_NAME}"; then
  kind create cluster --name "${CLUSTER_NAME}" \
    --config "${ROOT_DIR}/hack/kind/kind-dev.yaml" \
    --image "${KIND_NODE_IMAGE}"
else
  log "cluster already exists, skipping create"
fi

log "2/20: Cilium ${CILIUM_VERSION} (verified: real NetworkPolicy enforcement, unlike kindnet)"
helm repo add cilium https://helm.cilium.io/ >/dev/null 2>&1 || true
helm repo update cilium >/dev/null
helm upgrade --install cilium cilium/cilium --version "${CILIUM_VERSION}" \
  --namespace kube-system \
  --set kubeProxyReplacement=false \
  --set image.pullPolicy=IfNotPresent \
  --set ipam.mode=kubernetes \
  --wait --timeout 5m
kubectl wait --for=condition=Ready nodes --all --timeout=120s

log "3/20: cert-manager ${CERT_MANAGER_VERSION} (our admission webhooks need it)"
kubectl apply -f "https://github.com/cert-manager/cert-manager/releases/download/${CERT_MANAGER_VERSION}/cert-manager.yaml"
kubectl -n cert-manager wait --for=condition=Available --timeout=120s deployment --all

log "4/20: kagent ${KAGENT_VERSION} CRDs + operator (bundled dev Postgres; demo agents disabled)"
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

log "5/20: agent-sandbox ${AGENT_SANDBOX_VERSION} (CRDs + controller, self-managed webhook certs — no cert-manager wiring needed)"
kubectl apply -f "https://github.com/kubernetes-sigs/agent-sandbox/releases/download/${AGENT_SANDBOX_VERSION}/sandbox-with-extensions.yaml"
kubectl -n agent-sandbox-system wait --for=condition=Available --timeout=120s deployment --all

log "6/20: mockllm (deterministic OpenAI-compatible test double, no vendor keys)"
kubectl create ns "${AGENTIDP_NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -
docker build -t agentidp/mockllm:dev "${ROOT_DIR}/images/mockllm"
kind load docker-image agentidp/mockllm:dev --name "${CLUSTER_NAME}"
kubectl apply -n "${AGENTIDP_NAMESPACE}" -f "${ROOT_DIR}/hack/kind/manifests/mockllm.yaml"
kubectl -n "${AGENTIDP_NAMESPACE}" wait --for=condition=Available deployment/mockllm --timeout=60s

log "7/20: harness-echo (reference BYO harness image)"
docker build -t agentidp/harness-echo:dev "${ROOT_DIR}/images/harness-echo"
kind load docker-image agentidp/harness-echo:dev --name "${CLUSTER_NAME}"

log "8/20: shared 'pool-standard' SandboxWarmPool (dummy gvisor RuntimeClass -> runc on kind, D10)"
kubectl apply -f "${ROOT_DIR}/hack/kind/manifests/sandbox-pool-standard.yaml"

log "9/20: LiteLLM ${LITELLM_VERSION} + its dedicated Postgres (provider router, M7)"
kubectl apply -n "${AGENTIDP_NAMESPACE}" -f "${ROOT_DIR}/hack/kind/manifests/litellm.yaml"
kubectl -n "${AGENTIDP_NAMESPACE}" rollout status deployment/litellm-postgres --timeout=60s
kubectl -n "${AGENTIDP_NAMESPACE}" rollout status deployment/litellm --timeout=180s

log "10/20: usage-postgres (M9 metering pipeline's own dedicated Postgres, separate from litellm-postgres)"
kubectl apply -n "${AGENTIDP_NAMESPACE}" -f "${ROOT_DIR}/hack/kind/manifests/usage-postgres.yaml"
kubectl -n "${AGENTIDP_NAMESPACE}" rollout status deployment/usage-postgres --timeout=60s

log "11/20: usage-ingest image (M9 — OTLP/HTTP receiver, writes UsageEvents into usage-postgres)"
USAGE_INGEST_IMG=agentidp/usage-ingest:dev
docker build -t "${USAGE_INGEST_IMG}" -f "${ROOT_DIR}/Dockerfile.usage-ingest" "${ROOT_DIR}"
kind load docker-image "${USAGE_INGEST_IMG}" --name "${CLUSTER_NAME}"
kubectl apply -n "${AGENTIDP_NAMESPACE}" -f "${ROOT_DIR}/hack/kind/manifests/usage-ingest.yaml"
kubectl -n "${AGENTIDP_NAMESPACE}" rollout restart deployment/usage-ingest
kubectl -n "${AGENTIDP_NAMESPACE}" rollout status deployment/usage-ingest --timeout=60s

log "12/20: OTel Collector ${OTEL_COLLECTOR_IMAGE} (forwards LiteLLM's spans to usage-ingest)"
kubectl apply -n "${AGENTIDP_NAMESPACE}" -f "${ROOT_DIR}/hack/kind/manifests/otel-collector.yaml"
kubectl -n "${AGENTIDP_NAMESPACE}" rollout status deployment/otel-collector --timeout=60s

log "13/20: KubeRay operator ${KUBERAY_OPERATOR_VERSION} (serving, M8 — RayService CRD + controller)"
helm repo add kuberay https://ray-project.github.io/kuberay-helm/ >/dev/null 2>&1 || true
helm repo update kuberay >/dev/null
helm upgrade --install kuberay-operator kuberay/kuberay-operator \
  --version "${KUBERAY_OPERATOR_VERSION}" -n kuberay-system --create-namespace \
  --wait --timeout 5m

log "14/20: agentidp-pipelines namespace (Argo Workflow runs land here, D9)"
kubectl create ns agentidp-pipelines --dry-run=client -o yaml | kubectl apply -f -
# GOTCHA (verified live, Aug 2026): quick-start-minimal's RBAC only grants its own "argo"
# namespace's ServiceAccounts the workflowtaskresults create/patch every step's emissary
# executor needs to report status/outputs back — every Workflow submitted into a different
# namespace (ours) 403s with "workflowtaskresults ... is forbidden" for its default SA.
# Grant the same minimum permission quick-start-minimal's own "executor" Role documents.
kubectl apply -n agentidp-pipelines -f - <<'RBAC'
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: argo-executor
rules:
- apiGroups: [argoproj.io]
  resources: [workflowtaskresults]
  verbs: [create, patch]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: argo-executor-default
subjects:
- kind: ServiceAccount
  name: default
  namespace: agentidp-pipelines
roleRef:
  kind: Role
  name: argo-executor
  apiGroup: rbac.authorization.k8s.io
RBAC

log "15/20: Argo Workflows ${ARGO_WORKFLOWS_VERSION} (pipelines core, M10a — quick-start-minimal, cluster-wide controller so it can watch agentidp-pipelines from its own 'argo' namespace)"
kubectl create ns argo --dry-run=client -o yaml | kubectl apply -f -
# --server-side, not plain apply: Argo's Workflow/WorkflowTemplate/ClusterWorkflowTemplate
# CRDs are large enough (~2MB+ of embedded OpenAPI schema each) that a client-side apply's
# kubectl.kubernetes.io/last-applied-configuration annotation exceeds the apiserver's
# 262144-byte annotation limit and every one of them is rejected — a real error hit live
# against this exact manifest. Server-side apply doesn't use that annotation at all.
# --force-conflicts: reruns must be able to reclaim workflow-controller-configmap's
# data.artifactRepository key from the field manager the later `kubectl patch` step below
# creates on the first run — that patch deliberately overrides quick-start-minimal's own
# (broken — see the GOTCHA below) default, and a plain re-apply here would otherwise 409.
kubectl apply --server-side --force-conflicts -n argo -f \
  "https://github.com/argoproj/argo-workflows/releases/download/${ARGO_WORKFLOWS_VERSION}/quick-start-minimal.yaml"
kubectl -n argo wait --for=condition=Available --timeout=180s deployment --all

log "16/20: MinIO (models bucket backing ModelArtifact.status.uri) + the aidp-model-onboarding/aidp-finetune-export-publish ClusterWorkflowTemplates"
kubectl apply -n "${AGENTIDP_NAMESPACE}" -f "${ROOT_DIR}/hack/kind/manifests/minio.yaml"
kubectl -n "${AGENTIDP_NAMESPACE}" rollout status deployment/minio --timeout=60s
# The bucket-creation Job is a separate manifest applied only now, after MinIO is
# confirmed ready — see minio-bucket-job.yaml's doc for the startup race this avoids.
kubectl -n "${AGENTIDP_NAMESPACE}" delete job minio-create-models-bucket --ignore-not-found
kubectl apply -n "${AGENTIDP_NAMESPACE}" -f "${ROOT_DIR}/hack/kind/manifests/minio-bucket-job.yaml"
kubectl -n "${AGENTIDP_NAMESPACE}" wait --for=condition=complete --timeout=60s job/minio-create-models-bucket
kubectl apply -f "${ROOT_DIR}/hack/kind/manifests/argo-model-onboarding.yaml"
kubectl apply -f "${ROOT_DIR}/hack/kind/manifests/argo-finetune-export-publish.yaml"

# GOTCHA (verified live, Aug 2026): quick-start-minimal's own default artifactRepository
# config points at a fictional `plugin: {name: test}` driver that isn't installed anywhere
# — any template using outputs.parameters[].valueFrom.path (which is implemented via the
# artifact system even for small values) fails with "artifact driver test not found". Point
# it at our own MinIO instead. The credential Secret lives in agentidp-pipelines, not argo:
# Argo resolves an artifact repository's accessKeySecret/secretKeySecret in the *workflow's*
# own namespace, and every Workflow this operator submits runs in agentidp-pipelines.
kubectl create secret generic minio-artifact-cred -n agentidp-pipelines \
  --from-literal=accesskey=minioadmin --from-literal=secretkey=minioadmin123 \
  --dry-run=client -o yaml | kubectl apply -f -
kubectl patch configmap workflow-controller-configmap -n argo --type merge -p "$(cat <<EOF
{"data":{"artifactRepository":"archiveLogs: true\ns3:\n  bucket: models\n  endpoint: minio.${AGENTIDP_NAMESPACE}.svc.cluster.local:9000\n  insecure: true\n  accessKeySecret:\n    name: minio-artifact-cred\n    key: accesskey\n  secretKeySecret:\n    name: minio-artifact-cred\n    key: secretkey\n"}}
EOF
)"
kubectl -n argo rollout restart deployment/workflow-controller
kubectl -n argo rollout status deployment/workflow-controller --timeout=60s

log "17/20: our CRDs"
make -C "${ROOT_DIR}" install

log "18/20: our operator image"
IMG=agentidp/controller:dev
docker build -t "${IMG}" "${ROOT_DIR}"
kind load docker-image "${IMG}" --name "${CLUSTER_NAME}"

log "19/20: guardian image (M6 sidecar shim — Intutic contract, injected into sandboxed harnesses)"
GUARDIAN_IMG=agentidp/guardian:dev
docker build -t "${GUARDIAN_IMG}" -f "${ROOT_DIR}/Dockerfile.guardian" "${ROOT_DIR}"
kind load docker-image "${GUARDIAN_IMG}" --name "${CLUSTER_NAME}"

log "20/20: deploy our operator (points ExternalAPI ModelConfigs at mockllm/LiteLLM for e2e)"
IMG="${IMG}" make -C "${ROOT_DIR}" deploy
kubectl set env deployment/agentidp-controller-manager -n "${AGENTIDP_NAMESPACE}" \
  "TEST_MODEL_BASE_URL_OVERRIDE=http://mockllm.${AGENTIDP_NAMESPACE}.svc.cluster.local:8000/v1" \
  "LITELLM_BASE_URL=http://litellm.${AGENTIDP_NAMESPACE}.svc.cluster.local:4000" \
  "LITELLM_MASTER_KEY=sk-dev-master-key-not-for-prod" \
  "GUARDIAN_IMAGE=${GUARDIAN_IMG}" \
  "VLLM_STANDALONE_IMAGE=${VLLM_CPU_IMAGE}" \
  "USAGE_POSTGRES_DSN=postgres://usage:usage-dev-password@usage-postgres.${AGENTIDP_NAMESPACE}.svc.cluster.local:5432/usage?sslmode=disable"
# The image tag above is a floating ":dev" tag reused on every rerun — kubectl apply sees
# an unchanged Deployment spec and skips the rollout even though `kind load` just replaced
# the tag's underlying image on every node, so a rerun would otherwise keep the OLD binary
# running (a real gotcha hit while building M5's sandbox adapter). Force a restart so a
# rerun always ends up running what was just built.
kubectl -n "${AGENTIDP_NAMESPACE}" rollout restart deployment/agentidp-controller-manager
kubectl -n "${AGENTIDP_NAMESPACE}" rollout status deployment/agentidp-controller-manager --timeout=120s

log "done. Try: kubectl apply -f ${ROOT_DIR}/config/samples/platform_v1alpha1_managedagent.yaml"
log "NOTE: pick a model name that doesn't collide with a vendor pattern (e.g. \"mockllm\", not \"claude-*\"/\"gpt-*\") — see pkg/kagent/modelconfig_builder.go's GOTCHA note."
