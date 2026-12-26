#!/usr/bin/env bash
# hack/kind/bootstrap.sh — stands up the full dev/e2e kind cluster for Agent-IDP.
#
# M11 rewrite: every "our own" component (operator, webhooks, CRDs, LiteLLM+Postgres, the
# metering stack, MinIO+bucket, both Argo ClusterWorkflowTemplates, the shared sandbox warm
# pool, mockllm/harness-echo test doubles) now deploys through one `helm upgrade --install`
# of charts/agent-idp — see that chart's README for the full inventory and the honest scope
# boundary on what it does and doesn't automate (the Argo artifactRepository patch below
# stays imperative on purpose). Only genuine third-party upstreams (Cilium, cert-manager,
# kagent, agent-sandbox, KubeRay operator, Argo Workflows itself, Kyverno) remain separate
# imperative steps here, per the plan's D7: those are documented prereqs, not Helm
# dependencies of our own chart, so a CRD upgrade in one of them can't silently break under
# `helm upgrade`.
#
# M12e addition: Volcano (KubeRay's batch-scheduler plugin, gang-scheduling RayService
# worker groups — supported since KubeRay v1.5.1) and Kueue (per-tenant GPU/CPU quota over
# Argo fine-tune Workflow pods via its plain-Pod integration) join the same "genuine
# third-party upstream, not a Helm dependency of our own chart" list above. Deliberately
# NOT stacked on the same workload — Kueue's RayService support force-flips spec.suspend
# and fights our scale-to-zero in-tree autoscaling, and Kueue+Volcano on one workload is
# undocumented upstream. See charts/agent-idp/README.md's scheduling section for the split.
#
# Every step below was run and verified manually against a real cluster (kind v0.32, kagent
# v0.9.12, Cilium 1.19.6, cert-manager v1.21.1, Argo Workflows v4.1.1, Kyverno v1.18.2,
# Volcano v1.15.1, Kueue v0.19.1, Aug 2026) before being captured here — this is not a blind
# translation of the design doc, it's the exact sequence proven to work, including fixes for
# problems only visible against a live cluster.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

# How long to wait for each upstream's Deployments to report Available. This is only ever an
# upper bound — a wait returns the moment the condition holds — so the default is the largest
# any single step needed locally (Argo's 180s), not the smallest that usually works.
#
# It is NOT enough on a cold CI runner: dispatched on a 4-vCPU GitHub runner (2026-09-20) the
# bootstrap reached step 12 of 15 and failed on Kueue at exactly this timeout, eleven installs
# deep with every image pulled cold. Raise it there instead of guessing per step:
#   READY_TIMEOUT=600s hack/kind/bootstrap.sh
READY_TIMEOUT="${READY_TIMEOUT:-180s}"
# shellcheck disable=SC1091
source "${ROOT_DIR}/hack/versions.env"

CLUSTER_NAME="${CLUSTER_NAME:-agentidp}"
LOCAL_REGISTRY_NAME="${LOCAL_REGISTRY_NAME:-kind-registry}"
LOCAL_REGISTRY_PORT="${LOCAL_REGISTRY_PORT:-5001}"
KAGENT_NAMESPACE="kagent"
# kagent is kagent 1.0: Agent Substrate + kagent ${KAGENT_V1_VERSION} (hack/kind/install-kagent-v1.sh)
# and the chart's v1alpha3 path. kagent 0.10.x was supported until 2026-10-23; a cluster that still
# serves it is refused below and must be rebuilt. hack/kind/kind-{dev,ci}.yaml carry the
# control-plane feature gates Substrate needs.
if [[ -n "${KAGENT_API_VERSION:-}" && "${KAGENT_API_VERSION}" != "v1alpha3" ]]; then
  echo "KAGENT_API_VERSION=${KAGENT_API_VERSION}: kagent 0.10.x (v1alpha2) is no longer supported; unset it" >&2
  exit 1
fi
# KAGENT_ADK_IMAGE: a digest-pinned golang-adk image the caller already knows skips resolving it
# through the Docker CLI (found on the snapshot lane: one transient registry failure there stops
# the whole bootstrap at step 4).
KAGENT_ADK_IMAGE="${KAGENT_ADK_IMAGE:-}"
AGENTIDP_NAMESPACE="agentidp-system"
CHART_DIR="${ROOT_DIR}/charts/agent-idp"

log() { echo "==> $*"; }

# manifest URL: a release manifest downloaded with retries into a cache, so a connection the
# network drops halfway (kubectl apply -f <url> has no retry) does not stop the bootstrap.
manifest() {
  local url="$1" dir="${TMPDIR:-/tmp}/agentidp-manifests" file
  file="${dir}/$(printf '%s' "${url}" | shasum -a 256 | cut -c1-16)-${url##*/}"
  mkdir -p "${dir}"
  if [[ ! -s "${file}" ]]; then
    curl -fsSL --retry 6 --retry-all-errors --retry-delay 5 -o "${file}.part" "${url}" || { echo "could not download ${url}" >&2; return 1; }
    mv -f "${file}.part" "${file}"
  fi
  printf '%s\n' "${file}"
}

# TARGET=gke stands the same platform up on an existing GKE cluster instead of kind — the closing
# lane (hack/serving/bootstrap-serving-gke.sh PLATFORM=full) runs it so the kind gates can run
# unchanged against real cloud infrastructure. It needs:
#   LANE_KUBECONFIG  a kubeconfig file holding ONLY the lane cluster (every step below uses it,
#                    never the ambient kubeconfig — a stray context once pointed this script at
#                    a real cluster, see the GOTCHA in step 1);
#   IMAGE_REGISTRY   where our images are cross-built (linux/amd64) and pushed, e.g.
#                    us-central1-docker.pkg.dev/<project>/aidp-lane; IMAGE_TAG their tag;
#   CHART_EXTRA_ARGS optional extra `helm upgrade` arguments (the serving lane's GPU engine images).
# GKE provides NetworkPolicy itself (Dataplane V2), so Cilium is skipped; the catalog harness
# images are not built (HARNESS_IMAGES) unless asked for.
TARGET="${TARGET:-kind}"
if [[ "${TARGET}" == "gke" ]]; then
  : "${LANE_KUBECONFIG:?TARGET=gke needs LANE_KUBECONFIG (a kubeconfig holding only the lane cluster)}"
  : "${IMAGE_REGISTRY:?TARGET=gke needs IMAGE_REGISTRY}"
  : "${IMAGE_TAG:?TARGET=gke needs IMAGE_TAG}"
  export KUBECONFIG="${LANE_KUBECONFIG}"
  lane_context="$(kubectl config current-context)"
  if [[ "$(kubectl config get-contexts -o name | wc -l | tr -d ' ')" != "1" || "${lane_context}" != gke_* ]]; then
    echo "LANE_KUBECONFIG must hold exactly one GKE context; it has: $(kubectl config get-contexts -o name | tr '\n' ' ')" >&2
    exit 1
  fi
  case "${lane_context}" in *intutic-staging*) echo "refusing to target ${lane_context}" >&2; exit 1 ;; esac
  HARNESS_IMAGES="${HARNESS_IMAGES-}"
  IMG_PREFIX="${IMAGE_REGISTRY}"
  IMG_TAG="${IMAGE_TAG}"
else
  IMG_PREFIX="ghcr.io/intutic"
  IMG_TAG="dev"
fi

# KIND_CONFIG overrides the node topology. The default is a control plane and one worker; a small CI
# runner needs hack/kind/kind-ci.yaml, which says why.
if [[ "${TARGET}" == "gke" ]]; then
log "1-2/15: GKE cluster ${lane_context} (created by the lane script; Dataplane V2 enforces NetworkPolicy)"
else
log "1/15: kind cluster '${CLUSTER_NAME}' (default CNI disabled; Cilium installed next)"
# grep without -q reads all of kind's output: under pipefail, -q's early exit can SIGPIPE kind
# and fail the pipeline, which would read as "no such cluster" (found live, Sep 2026).
if ! kind get clusters 2>/dev/null | grep -x "${CLUSTER_NAME}" >/dev/null; then
  kind create cluster --name "${CLUSTER_NAME}" \
    --config "${KIND_CONFIG:-${ROOT_DIR}/hack/kind/kind-dev.yaml}" \
    --image "${KIND_NODE_IMAGE}"
else
  log "cluster already exists, skipping create"
fi
# GOTCHA (found live, Sep 2026): `kind create cluster` sets the new cluster's context as
# kubectl's own current-context as a SIDE EFFECT of creation — but every step below this one
# uses plain `kubectl`/`helm` against whatever the AMBIENT default context is, with no
# explicit --context/--kubeconfig of its own. On a rerun that hits the "already exists"
# branch above, that side effect never fires, so this script silently inherits whatever
# context something ELSE on the machine last left current — including a real, unrelated
# cluster (this was caught live: a stray GKE context left over from other work made every
# `helm upgrade --install` below target a live GKE cluster instead of kind; Helm's own
# ownership-conflict check refused to actually write anything there, but it should never
# have been possible to point this script at a real cluster by accident in the first place).
# `kind export kubeconfig` is idempotent and safe to run unconditionally — merges/repoints
# this exact cluster's context into the default kubeconfig and sets it current, every run,
# regardless of which branch above fired.
kind export kubeconfig --name "${CLUSTER_NAME}"
# kind-registry: the registry kagent 1.0 byo Harnesses pull from. Substrate's atelet pulls an
# actor's image itself, by digest, never from a node's image store, so `kind load` cannot reach
# it; as in kagent's own kind setup (scripts/kind/setup-kind.sh) a registry:2 on the kind
# network serves localhost:5001 from the host, and atelet rewrites localhost:5001 to it
# (ATELET_LOCAL_REGISTRY below). Step 14 pushes the byo-capable harness images there.
if [[ "$(docker inspect -f '{{.State.Running}}' "${LOCAL_REGISTRY_NAME}" 2>/dev/null || true)" != "true" ]]; then
  docker rm -f "${LOCAL_REGISTRY_NAME}" >/dev/null 2>&1 || true
  docker run -d --restart=always -p "127.0.0.1:${LOCAL_REGISTRY_PORT}:5000" --network bridge \
    --name "${LOCAL_REGISTRY_NAME}" "registry:${REGISTRY_VERSION}"
fi
if [[ "$(docker inspect -f '{{json .NetworkSettings.Networks.kind}}' "${LOCAL_REGISTRY_NAME}")" == "null" ]]; then
  docker network connect kind "${LOCAL_REGISTRY_NAME}"
fi

log "1b/15: gVisor ${GVISOR_RELEASE} on every node (runsc, its containerd shim and its gvisor-bin helpers; RuntimeClass \"gvisor\" runs sandboxed agents in it, created in step 15)"
# The release tarball, fetched once per architecture and checked against the pinned digest.
for node in $(kind get nodes --name "${CLUSTER_NAME}"); do
  arch="$(docker exec "${node}" uname -m)"
  case "${arch}" in
    aarch64) want="${GVISOR_SHA512_AARCH64}" ;;
    x86_64) want="${GVISOR_SHA512_X86_64}" ;;
    *) echo "no gVisor release for node architecture ${arch}" >&2; exit 1 ;;
  esac
  dir="${ROOT_DIR}/bin/gvisor/${GVISOR_RELEASE}/${arch}"
  # .extracted marks a whole extraction (an older bootstrap kept only runsc and the shim).
  if [[ ! -e "${dir}/.extracted" ]]; then
    mkdir -p "${dir}"
    curl -fsSL -o "${dir}/gvisor.tar.bz2" "https://storage.googleapis.com/gvisor/releases/release/${GVISOR_RELEASE}/${arch}/gvisor.tar.bz2"
    got="$(shasum -a 512 "${dir}/gvisor.tar.bz2" | cut -d' ' -f1)"
    if [[ "${got}" != "${want}" ]]; then
      rm -f "${dir}/gvisor.tar.bz2"
      echo "gVisor ${GVISOR_RELEASE} ${arch}: sha512 ${got}, want ${want}" >&2
      exit 1
    fi
    # Everything the release ships: from 20261005.0 that includes gvisor-bin/, the separate sentry
    # binary (and helpers) runsc refuses to start a sandbox without (its sidecar policy is STRICT).
    tar -xjf "${dir}/gvisor.tar.bz2" -C "${dir}"
    rm -f "${dir}/gvisor.tar.bz2"
    touch "${dir}/.extracted"
  fi
  # containerd's CRI plugin learns the runsc handler once; a rerun with the binaries and the stanza
  # in place restarts nothing.
  if ! docker exec "${node}" grep -q 'runtimes.runsc\]' /etc/containerd/config.toml ||
    ! docker exec "${node}" cmp -s /usr/local/bin/runsc - <"${dir}/runsc" ||
    { [[ -d "${dir}/gvisor-bin" ]] && ! docker exec "${node}" test -x /usr/local/bin/gvisor-bin/gvisor_sentry; }; then
    docker cp "${dir}/runsc" "${node}:/usr/local/bin/runsc"
    docker cp "${dir}/containerd-shim-runsc-v1" "${node}:/usr/local/bin/containerd-shim-runsc-v1"
    if [[ -d "${dir}/gvisor-bin" ]]; then
      docker exec "${node}" rm -rf /usr/local/bin/gvisor-bin
      docker cp "${dir}/gvisor-bin" "${node}:/usr/local/bin/gvisor-bin"
    fi
    if ! docker exec "${node}" grep -q 'runtimes.runsc\]' /etc/containerd/config.toml; then
      docker exec "${node}" sh -c 'printf "\n[plugins.\"io.containerd.grpc.v1.cri\".containerd.runtimes.runsc]\n  runtime_type = \"io.containerd.runsc.v1\"\n" >> /etc/containerd/config.toml'
    fi
    docker exec "${node}" systemctl restart containerd
  fi
done
# For a second run, whose nodes come back from the restart above. A new cluster's nodes are not Ready
# before Cilium is installed below, so this only costs it the timeout.
kubectl wait --for=condition=Ready nodes --all --timeout=30s 2>/dev/null || true

# One operator replica: the chart's default of two need two nodes (they share a host port), so --wait
# never returns on a cluster of one.
log "2/15: Cilium ${CILIUM_VERSION} (verified: real NetworkPolicy enforcement, unlike kindnet)"
helm repo add cilium https://helm.cilium.io/ >/dev/null 2>&1 || true
helm repo update cilium >/dev/null
helm upgrade --install cilium cilium/cilium --version "${CILIUM_VERSION}" \
  --namespace kube-system \
  --set kubeProxyReplacement=false \
  --set image.pullPolicy=IfNotPresent \
  --set ipam.mode=kubernetes \
  --set operator.replicas=1 \
  --wait --timeout 5m
kubectl wait --for=condition=Ready nodes --all --timeout=120s
fi

log "3/15: cert-manager ${CERT_MANAGER_VERSION} (our admission webhooks need it)"
kubectl apply -f "$(manifest "https://github.com/cert-manager/cert-manager/releases/download/${CERT_MANAGER_VERSION}/cert-manager.yaml")"
kubectl -n cert-manager wait --for=condition=Available --timeout="${READY_TIMEOUT}" deployment --all

# A cluster that still runs kagent 0.10.x (agents.kagent.dev) cannot take kagent 1.0: one CRD group,
# no conversion.
if kubectl get crd agents.kagent.dev >/dev/null 2>&1; then
  echo "cluster ${CLUSTER_NAME} runs kagent 0.10.x (agents.kagent.dev is served), which is no longer supported; rebuild it:" >&2
  echo "  kind delete cluster --name ${CLUSTER_NAME} && hack/kind/bootstrap.sh" >&2
  exit 1
fi
# kagent 1.0 before 1.0.0-alpha5 served kagent.dev/v1alpha3. alpha5 renamed the group to
# api.kagent.dev and needs a clean database, so such a cluster is rebuilt rather than upgraded.
if kubectl get crd agenttemplates.kagent.dev >/dev/null 2>&1; then
  echo "cluster ${CLUSTER_NAME} runs kagent 1.0 from before 1.0.0-alpha5 (agenttemplates.kagent.dev); ${KAGENT_V1_VERSION} uses api.kagent.dev and a clean database." >&2
  echo "  kind delete cluster --name ${CLUSTER_NAME} && hack/kind/bootstrap.sh" >&2
  exit 1
fi
log "4/15: kagent ${KAGENT_V1_VERSION} + Agent Substrate ${SUBSTRATE_VERSION} (hack/kind/install-kagent-v1.sh)"
atelet_registry=""
[[ "${TARGET}" == "gke" ]] || atelet_registry="${LOCAL_REGISTRY_NAME}:5000"
KAGENT_ADK_IMAGE="$(KAGENT_ADK_IMAGE="${KAGENT_ADK_IMAGE}" KAGENT_NAMESPACE="${KAGENT_NAMESPACE}" READY_TIMEOUT="${READY_TIMEOUT}" \
  ATELET_LOCAL_REGISTRY="${atelet_registry}" "${ROOT_DIR}/hack/kind/install-kagent-v1.sh" | tee /dev/stderr | sed -n 's/^KAGENT_ADK_IMAGE=//p' | tail -1)"
[[ -n "${KAGENT_ADK_IMAGE}" ]] || { echo "install-kagent-v1.sh did not print KAGENT_ADK_IMAGE" >&2; exit 1; }

log "5/15: agent-sandbox ${AGENT_SANDBOX_VERSION} (CRDs + controller; v1.0 serves only v1beta1, with no conversion webhook)"
# agent-sandbox v1.0 removed v1alpha1. The API server refuses the new CRDs while a CRD still lists
# v1alpha1 in status.storedVersions, so an older install must be migrated first: v0.5.2+ rewrites
# objects to v1beta1 (see agent-sandbox's v0.5.x API migration guide). Any cluster this script made
# with v0.5.5 already stores only v1beta1.
for crd in sandboxes.agents.x-k8s.io sandboxclaims.extensions.agents.x-k8s.io \
  sandboxtemplates.extensions.agents.x-k8s.io sandboxwarmpools.extensions.agents.x-k8s.io; do
  stored="$(kubectl get crd "${crd}" -o jsonpath='{.status.storedVersions}' 2>/dev/null || true)"
  if [[ "${stored}" == *v1alpha1* ]]; then
    echo "${crd} still stores v1alpha1 (${stored}): migrate to v1beta1 before agent-sandbox ${AGENT_SANDBOX_VERSION}" >&2
    exit 1
  fi
done
kubectl apply -f "$(manifest "https://github.com/kubernetes-sigs/agent-sandbox/releases/download/${AGENT_SANDBOX_VERSION}/sandbox-with-extensions.yaml")"
# What a pre-1.0 install left behind for its conversion webhook (agent-sandbox v1.0.0's upgrade
# notes); nothing on a fresh cluster.
kubectl -n agent-sandbox-system delete svc/agent-sandbox-webhook-service secret/agent-sandbox-webhook-certs \
  role/agent-sandbox-controller rolebinding/agent-sandbox-controller --ignore-not-found
# Claims per warm pool, for the efficiency reports; its Service does not ask to be scraped.
kubectl -n agent-sandbox-system annotate service agent-sandbox-controller --overwrite prometheus.io/scrape=true prometheus.io/port=8080
kubectl -n agent-sandbox-system wait --for=condition=Available --timeout="${READY_TIMEOUT}" deployment --all

log "6/15: SPIRE ${SPIRE_CHART_VERSION} (M21 — server+agent DaemonSet+CSI driver+controller-manager, via spiffe/helm-charts-hardened's own spire-crds+spire chart pair; installed BEFORE agentgateway so agentgateway's own SPIFFE identity source (step 7) has a real csi.spiffe.io driver + Workload API socket to mount)"
helm repo add spiffe https://spiffe.github.io/helm-charts-hardened/ >/dev/null 2>&1 || true
helm repo update spiffe >/dev/null
helm upgrade --install spire-crds spiffe/spire-crds --version "${SPIRE_CRDS_CHART_VERSION}" \
  -n spire-server --create-namespace
helm upgrade --install spire spiffe/spire --version "${SPIRE_CHART_VERSION}" \
  -n spire-server \
  --set global.spire.trustDomain=agentidp.dev \
  --set global.spire.clusterName="${CLUSTER_NAME}" \
  --wait --timeout 5m
kubectl -n spire-server wait --for=condition=Ready pods -l app.kubernetes.io/name=agent --timeout=120s

log "7/15: Gateway API ${GATEWAY_API_VERSION} CRDs + Inference Extension ${GATEWAY_API_INFERENCE_EXTENSION_VERSION} + agentgateway ${AGENTGATEWAY_VERSION} (M15 traffic plane — fronts both kagent's per-agent Services and sandboxed agents' headless Services; installed after both exist as API groups so HTTPRoutes/AgentgatewayBackends this operator creates always have a real target group to validate against, even though neither hard-depends on live objects existing yet)"
# Gateway API's own CRDs (Gateway/HTTPRoute/GatewayClass/...) are a separate k8s-sigs
# project agentgateway does NOT bundle — install the standard channel first.
kubectl apply -f "$(manifest "https://github.com/kubernetes-sigs/gateway-api/releases/download/${GATEWAY_API_VERSION}/standard-install.yaml")"
# Gateway API Inference Extension's InferencePool (its stable v1 only): a ModelPool with
# spec.routing.mode InferencePool routes its model traffic through the Gateway to an endpoint
# picker. Before agentgateway, whose controller watches InferencePools when the extension is on.
kubectl apply -f "$(manifest "https://github.com/kubernetes-sigs/gateway-api-inference-extension/releases/download/${GATEWAY_API_INFERENCE_EXTENSION_VERSION}/v1-manifests.yaml")"
# llm-d's InferenceObjective (a ModelPool's routing.objectives; the endpoint picker reads them) and
# InferenceModelRewrite, at the router release the endpoint picker runs.
for crd in inferenceobjectives inferencemodelrewrites; do
  kubectl apply --server-side -f "$(manifest "https://raw.githubusercontent.com/llm-d/llm-d-router/${LLM_D_ROUTER_VERSION}/config/crd/bases/llm-d.ai_${crd}.yaml")"
done
# CRD chart before control plane — verified live (kind, Aug 2026): installing the
# "agentgateway" control-plane chart before agentgateway-crds' CRDs exist crash-loops the
# controller (it watches AgentgatewayBackend/AgentgatewayModel/AgentgatewayParameters/
# AgentgatewayPolicy on startup).
helm upgrade --install agentgateway-crds "oci://cr.agentgateway.dev/charts/agentgateway-crds" \
  -n agentgateway-system --create-namespace --version "${AGENTGATEWAY_VERSION}" \
  --wait --timeout 3m
helm upgrade --install agentgateway "oci://cr.agentgateway.dev/charts/agentgateway" \
  -n agentgateway-system --version "${AGENTGATEWAY_VERSION}" \
  --set inferenceExtension.enabled=true \
  --wait --timeout 3m
# gatewayClassName/controllerName are left at their built-in defaults ("agentgateway" /
# "agentgateway.dev/agentgateway") — the controller self-registers the GatewayClass on
# startup (verified live: no separate GatewayClass manifest needed or shipped by the chart).

# GKE admits pods at the system-node-critical / system-cluster-critical priority classes only in a
# namespace whose ResourceQuota scopes them in (kube-system has one by default); Volcano's
# admission-init job and several other upstreams run at those priorities, and without the quota
# their pods are refused ("insufficient quota to match these scopes", found live on the closing
# lane, 2026-09-26). Each upstream namespace below gets the same allowance kube-system has.
if [[ "${TARGET}" == "gke" ]]; then
  for ns in volcano-system kuberay-system argo argo-events kyverno kueue-system external-secrets \
    spire-server spire-system agent-sandbox-system agentgateway-system cert-manager ate-system kagent; do
    kubectl create ns "${ns}" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
    cat <<EOF | kubectl apply -f - >/dev/null
apiVersion: v1
kind: ResourceQuota
metadata:
  name: critical-pods
  namespace: ${ns}
spec:
  hard:
    pods: "1000"
  scopeSelector:
    matchExpressions:
    - {operator: In, scopeName: PriorityClass, values: [system-node-critical, system-cluster-critical]}
EOF
  done
fi

if [[ "${TARGET}" != "gke" ]]; then
log "7b/15: metrics-server ${METRICS_SERVER_CHART_VERSION} (the resource metrics API a Standalone ModelPool's HorizontalPodAutoscaler reads; GKE ships its own)"
helm repo add metrics-server https://kubernetes-sigs.github.io/metrics-server/ >/dev/null 2>&1 || true
helm repo update metrics-server >/dev/null
# kind's kubelets serve self-signed certificates.
helm upgrade --install metrics-server metrics-server/metrics-server --version "${METRICS_SERVER_CHART_VERSION}" \
  -n kube-system --set 'args={--kubelet-insecure-tls}' --wait --timeout 3m
fi

log "7c/15: Prometheus (chart ${PROMETHEUS_CHART_VERSION}, server only) + KEDA ${KEDA_VERSION} (a Standalone ModelPool with autoscaling.metric QueueDepth scales on its engine's queue: Prometheus scrapes it, a KEDA ScaledObject queries Prometheus)"
helm repo add prometheus-community https://prometheus-community.github.io/helm-charts >/dev/null 2>&1 || true
helm repo add kedacore https://kedacore.github.io/charts >/dev/null 2>&1 || true
helm repo update prometheus-community kedacore >/dev/null
prometheus_extra=()
[[ "${WITH_OPENCOST:-0}" == "1" ]] && prometheus_extra=(-f "${ROOT_DIR}/hack/kind/prometheus-model-pools.yaml")
helm upgrade --install prometheus prometheus-community/prometheus --version "${PROMETHEUS_CHART_VERSION}" \
  -n monitoring --create-namespace \
  --set alertmanager.enabled=false --set prometheus-pushgateway.enabled=false \
  --set prometheus-node-exporter.enabled=false --set kube-state-metrics.enabled=false \
  --set server.persistentVolume.enabled=false --set server.global.scrape_interval=15s \
  ${prometheus_extra[@]+"${prometheus_extra[@]}"} --wait --timeout 5m
if [[ "${WITH_OPENCOST:-0}" == "1" ]]; then
  # What each pod costs, for the efficiency reports; it reads and is scraped by this Prometheus.
  log "7d/15: OpenCost (chart ${OPENCOST_CHART_VERSION}, hack/kind/install-opencost.sh)"
  "${ROOT_DIR}/hack/kind/install-opencost.sh"
fi
helm upgrade --install keda kedacore/keda --version "${KEDA_VERSION}" -n keda --create-namespace --wait --timeout 5m
# One replica of each part. The operator uses it only with KEDA_HTTP_NAMESPACE, which M70 sets.
helm upgrade --install http-add-on kedacore/keda-add-ons-http --version "${KEDA_HTTP_ADDON_VERSION}" -n keda \
  --set interceptor.replicas.min=1 --set interceptor.replicas.max=1 --set scaler.replicas=1 --wait --timeout 5m

log "8/15: Volcano ${VOLCANO_VERSION} (gang scheduler for RayService worker groups, M12e — installed BEFORE KubeRay so its CRDs/webhook exist before KubeRay's volcano batch-scheduler plugin starts)"
helm repo add volcano-sh https://volcano-sh.github.io/helm-charts >/dev/null 2>&1 || true
helm repo update volcano-sh >/dev/null
helm upgrade --install volcano volcano-sh/volcano --version "${VOLCANO_VERSION}" \
  -n volcano-system --create-namespace \
  --wait --timeout 5m

# KubeRay runs one batch scheduler per install: Volcano, or KAI with WITH_KAI=1 (M66).
KUBERAY_BATCH_SCHEDULER=volcano
[[ "${WITH_KAI:-0}" == "1" ]] && KUBERAY_BATCH_SCHEDULER=kai-scheduler
log "9/15: KubeRay operator ${KUBERAY_OPERATOR_VERSION} (serving, M8 — RayService CRD + controller; M12e: batchScheduler.name=volcano so RayService worker groups gang-schedule through Volcano's auto-created PodGroup)"
helm repo add kuberay https://ray-project.github.io/kuberay-helm/ >/dev/null 2>&1 || true
helm repo update kuberay >/dev/null
helm upgrade --install kuberay-operator kuberay/kuberay-operator \
  --version "${KUBERAY_OPERATOR_VERSION}" -n kuberay-system --create-namespace \
  --set "batchScheduler.name=${KUBERAY_BATCH_SCHEDULER}" \
  --wait --timeout 5m
if [[ "${WITH_KAI:-0}" == "1" ]]; then
  # M66: KAI Scheduler for serving pods, before the chart (its kai.enabled Queues need KAI's CRDs).
  log "9b/15: KAI Scheduler ${KAI_VERSION} (hack/kind/install-kai.sh)"
  "${ROOT_DIR}/hack/kind/install-kai.sh"
fi

log "10/15: Argo Workflows ${ARGO_WORKFLOWS_VERSION} (pipelines core, M10a — quick-start-minimal, cluster-wide controller so it can watch agentidp-pipelines from its own 'argo' namespace)"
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
  "$(manifest "https://github.com/argoproj/argo-workflows/releases/download/${ARGO_WORKFLOWS_VERSION}/quick-start-minimal.yaml")"
# quick-start-minimal bundles its own MinIO (an old quay.io tag that no longer pulls — found live
# 2026-09-24, 401 from quay.io) and an httpbin demo; neither is used: the artifact repository is
# pointed at the chart's MinIO below. Drop them so the readiness wait is on Argo itself.
kubectl -n argo delete deployment minio httpbin --ignore-not-found >/dev/null
kubectl -n argo delete service minio httpbin --ignore-not-found >/dev/null
kubectl -n argo wait --for=condition=Available --timeout="${READY_TIMEOUT}" deployment --all

log "10b/15: Argo Events ${ARGO_EVENTS_VERSION} (row 6, M19b — cluster-wide controller; the chart renders the EventBus + sensor ServiceAccount in the pipelines namespace)"
kubectl create ns argo-events --dry-run=client -o yaml | kubectl apply -f -
kubectl apply --server-side --force-conflicts -n argo-events -f \
  "$(manifest "https://github.com/argoproj/argo-events/releases/download/${ARGO_EVENTS_VERSION}/install.yaml")"
kubectl -n argo-events wait --for=condition=Available --timeout="${READY_TIMEOUT}" deployment --all

log "11/15: Kyverno ${KYVERNO_VERSION} (policy engine — M11's baseline ClusterPolicies need its CRDs live before our chart applies them)"
helm repo add kyverno https://kyverno.github.io/kyverno/ >/dev/null 2>&1 || true
helm repo update kyverno >/dev/null
helm upgrade --install kyverno kyverno/kyverno --version "${KYVERNO_VERSION}" \
  -n kyverno --create-namespace \
  --wait --timeout 5m

log "12/15: Kueue ${KUEUE_VERSION} (per-tenant GPU/CPU quota over Argo fine-tune Workflow pods, M12e — see charts/agent-idp/README.md for why this stays off the RayService serving path)"
# --server-side, not plain apply: same large-CRD annotation-limit reason as the Argo step
# below (Kueue's CRDs embed similarly large OpenAPI schemas).
kubectl apply --server-side -f "$(manifest "https://github.com/kubernetes-sigs/kueue/releases/download/${KUEUE_VERSION}/manifests.yaml")"
kubectl -n kueue-system wait --for=condition=Available --timeout="${READY_TIMEOUT}" deployment --all
# GOTCHA (verified live, Aug 2026): kueue-webhook-service has no Endpoints for a few seconds
# right after the Deployment goes Available — any ClusterQueue/LocalQueue/ResourceFlavor
# apply in that window is rejected by the admission webhook with a connection-refused error.
# Wait for at least one endpoint before touching Kueue objects (our chart's default queues,
# below, or TenantReconciler's per-tenant queues once the operator is up).
for i in $(seq 1 30); do
  eps="$(kubectl -n kueue-system get endpoints kueue-webhook-service -o jsonpath='{.subsets[*].addresses[*].ip}' 2>/dev/null || true)"
  [ -n "${eps}" ] && break
  sleep 2
done
# "pod" is one of Kueue's default-enabled integrations.frameworks since v0.16 — no config
# change needed for the plain-Pod path our Argo Workflow pods use. Kueue's documented default
# managedJobsNamespaceSelector already excludes only kube-system/kueue-system, so
# agentidp-pipelines is managed out of the box — deliberately NOT patching
# kueue-manager-config's controller_manager_config.yaml here: it's a single opaque YAML
# string (like our own serveConfigV2), and blindly overwriting it risks silently dropping
# whatever else Kueue's default install ships there (leader election, webhook port, etc.)
# without a live install in front of us to diff against. templates/argo-integration/
# workflow-templates.yaml still labels the namespace kueue-managed=true as a forward-looking,
# harmless marker in case a real deployment tightens the default selector — NOT relied on by
# this bootstrap. ASSUMPTION, not yet live-verified: that fine-tune Workflow pods get real
# Kueue Workload objects under the documented default with no ConfigMap patch — confirm this
# during the live GKE Kueue-quota validation and correct this comment/add the patch back
# (properly, diffed against a real install) if the default doesn't hold as documented.

log "13/15: External Secrets Operator ${EXTERNAL_SECRETS_VERSION} (external-secrets.io/v1 CRDs — our own chart's SecretStore/ExternalSecret templates and ToolBindingReconciler's credentialSource=external path both need these live before they apply, same reasoning as Kyverno's placement above)"
helm repo add external-secrets https://charts.external-secrets.io >/dev/null 2>&1 || true
helm repo update external-secrets >/dev/null
helm upgrade --install external-secrets external-secrets/external-secrets \
  --version "${EXTERNAL_SECRETS_VERSION}" -n external-secrets --create-namespace \
  --wait --timeout 5m

log "14/15: build + load our own images (controller, guardian, intutic-proxy, intutic-gates, nemo-shim, gateway-extproc, usage-ingest, mockllm, mock-mcp, mock-billing, mock-utcp, mock-multica, connector, sandbox-server, sandbox-exec, openrl-server, openrl-tiny-loop, harness-echo, model-onboard, harbor-runner, harness-chat + the light and vendor catalog harnesses, a2acaller, memory-mcp)"
kubectl create ns "${AGENTIDP_NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -
# GOTCHA (found live, kind, Aug 2026): a buildx-backed `docker build` attaches a
# provenance/SBOM attestation manifest to the image by default, turning even a
# single-platform build into a manifest LIST. `kind load docker-image` (docker save + `ctr
# images import --all-platforms`) then fails with "content digest ... not found" — it tries
# to import the attestation manifest's own referenced content, which was never actually
# pulled/built. --provenance=false skips attaching it, keeping the image loadable.
# image <name> <context> [docker build args...] builds one of our images as ${IMG_PREFIX}/<name>:${IMG_TAG}:
# on kind a local build loaded into the nodes, on GKE a linux/amd64 cross-build pushed to IMAGE_REGISTRY.
image() {
  local name="$1" context="$2"; shift 2
  local ref="${IMG_PREFIX}/${name}:${IMG_TAG}"
  if [[ "${TARGET}" == "gke" ]]; then
    docker buildx build --platform=linux/amd64 --provenance=false --push -t "${ref}" "$@" "${context}"
  else
    docker build --provenance=false -t "${ref}" "$@" "${context}"
    kind load docker-image "${ref}" --name "${CLUSTER_NAME}"
  fi
}
image controller "${ROOT_DIR}"
image guardian "${ROOT_DIR}" -f "${ROOT_DIR}/Dockerfile.guardian"
image intutic-proxy "${ROOT_DIR}/images/intutic-proxy" --build-arg "INTUTIC_VERSION=${INTUTIC_VERSION}" \
  --build-arg "INTUTIC_PROXY_SHA256_ARM64=${INTUTIC_PROXY_SHA256_ARM64}" --build-arg "INTUTIC_PROXY_SHA256_AMD64=${INTUTIC_PROXY_SHA256_AMD64}"
image intutic-gates "${ROOT_DIR}/images/intutic-gates"
image nemo-shim "${ROOT_DIR}" -f "${ROOT_DIR}/Dockerfile.nemo-shim"
image gateway-extproc "${ROOT_DIR}" -f "${ROOT_DIR}/Dockerfile.gateway-extproc"
image usage-ingest "${ROOT_DIR}" -f "${ROOT_DIR}/Dockerfile.usage-ingest"
image mockllm "${ROOT_DIR}/images/mockllm"
image mock-mcp "${ROOT_DIR}/images/mock-mcp"
image mock-billing "${ROOT_DIR}/images/mock-billing"
image mock-utcp "${ROOT_DIR}/images/mock-utcp"
image mock-multica "${ROOT_DIR}/images/mock-multica"
image connector "${ROOT_DIR}" -f "${ROOT_DIR}/Dockerfile.connector"
image sandbox-server "${ROOT_DIR}" -f "${ROOT_DIR}/Dockerfile.sandbox-server"
image sandbox-exec "${ROOT_DIR}" -f "${ROOT_DIR}/Dockerfile.sandbox-exec"
# M55: OpenRL in CPU single-process mode, and upstream's tiny RL loop as M55's loop.
image openrl-server "${ROOT_DIR}/images/openrl" --target server --build-arg "OPENRL_VERSION=${OPENRL_VERSION}"
image openrl-tiny-loop "${ROOT_DIR}/images/openrl" --target tiny-loop --build-arg "OPENRL_VERSION=${OPENRL_VERSION}"
# arc-kagent-bridge, the kagent 1.0 byo entrypoint every harness image carries: built (and on GKE
# pushed) first, since the harness images copy it in.
BRIDGE_IMAGE="${IMG_PREFIX}/arc-kagent-bridge:${IMG_TAG}"
image arc-kagent-bridge "${ROOT_DIR}" -f "${ROOT_DIR}/sdk/go/arc/cmd/arc-kagent-bridge/Dockerfile"
image harness-echo "${ROOT_DIR}" -f "${ROOT_DIR}/images/harness-echo/Dockerfile" --build-arg "BRIDGE_IMAGE=${BRIDGE_IMAGE}"
# The model-onboarding pipeline step (images/model-onboard): the chart's workflowTemplates.onboardImage.
image model-onboard "${ROOT_DIR}/images/model-onboard" \
  --build-arg "HUGGINGFACE_HUB_VERSION=${HUGGINGFACE_HUB_VERSION}" --build-arg "BOTO3_VERSION=${BOTO3_VERSION}" \
  --build-arg "REQUESTS_VERSION=${REQUESTS_VERSION}"
# Harbor's runner with the platform's environment plug-in (images/harbor-runner): M60 and M60b run it
# as a Job. Before 2026-11-28 nothing built it, so a fresh lab failed both (ImagePullBackOff).
image harbor-runner "${ROOT_DIR}" -f "${ROOT_DIR}/images/harbor-runner/Dockerfile" --build-arg "HARBOR_VERSION=${HARBOR_VERSION}"
# The catalog harness images (Slice C): images/harness-<type> on images/arc-shim, versions from
# hack/versions.env, built and loaded by one script so bootstrap, `make harness-images` and CI agree.
# HARNESS_IMAGES names the set (default: harness-chat and the catalog's light and vendor tiers,
# from hack/harness-catalog.yaml, the classes e2e-fast runs: M25 the light tier, M51 the vendor
# tier; the heavy coding-agent images are minutes each); on GKE it is empty unless set, and the
# catalog keeps its ghcr.io references.
# shellcheck disable=SC2086
if [[ "${TARGET}" != "gke" ]]; then
  KIND_CLUSTER="${CLUSTER_NAME}" BRIDGE_IMAGE="${BRIDGE_IMAGE}" BUILD_BRIDGE=0 \
    "${ROOT_DIR}/hack/build-harness-images.sh" --load ${HARNESS_IMAGES:-chat $(python3 "${ROOT_DIR}/hack/gen-harness-catalog.py" images --tier light) $(python3 "${ROOT_DIR}/hack/gen-harness-catalog.py" images --tier vendor)}
else
  # The reference Python harness only (M8's GPU nightly runs it against a real model).
  image harness-chat "${ROOT_DIR}/images" -f "${ROOT_DIR}/images/harness-chat/Dockerfile" --build-arg "BRIDGE_IMAGE=${BRIDGE_IMAGE}"
fi
# The byo-capable harness images kagent 1.0 runs as byo Harnesses go to kind-registry too
# (atelet pulls them by digest; M33 resolves each tag's digest from the registry).
if [[ "${TARGET}" != "gke" ]]; then
  for name in ${LOCAL_REGISTRY_IMAGES:-harness-echo harness-langgraph sandbox-exec}; do
    docker tag "${IMG_PREFIX}/${name}:${IMG_TAG}" "localhost:${LOCAL_REGISTRY_PORT}/${name}:${IMG_TAG}"
    docker push "localhost:${LOCAL_REGISTRY_PORT}/${name}:${IMG_TAG}"
  done
  # Sandbox services on a substrate class mount the exec daemon by digest (M54).
  exec_digest="$(curl -fsSI -H 'Accept: application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json' \
    "http://localhost:${LOCAL_REGISTRY_PORT}/v2/sandbox-exec/manifests/${IMG_TAG}" | awk 'tolower($1)=="docker-content-digest:" {print $2}' | tr -d '\r')"
  [[ "${exec_digest}" == sha256:* ]] || { echo "could not resolve sandbox-exec's digest in kind-registry" >&2; exit 1; }
  SANDBOX_EXEC_SUBSTRATE_IMAGE="localhost:${LOCAL_REGISTRY_PORT}/sandbox-exec@${exec_digest}"
else
  # On GKE atelet pulls the exec daemon from the lane registry, by digest (M54).
  exec_digest="$(docker buildx imagetools inspect "${IMG_PREFIX}/sandbox-exec:${IMG_TAG}" --format '{{.Manifest.Digest}}')"
  [[ "${exec_digest}" == sha256:* ]] || { echo "could not resolve sandbox-exec's digest in ${IMG_PREFIX}" >&2; exit 1; }
  SANDBOX_EXEC_SUBSTRATE_IMAGE="${IMG_PREFIX}/sandbox-exec@${exec_digest}"
fi
image a2acaller "${ROOT_DIR}" -f "${ROOT_DIR}/Dockerfile.a2acaller"
image memory-mcp "${ROOT_DIR}" -f "${ROOT_DIR}/Dockerfile.memory-mcp"
if [[ "${WITH_PUTER:-0}" == "1" ]]; then
  # Puter's model adapter and the tool server for its files (hack/puter); Puter is upstream's image.
  image puter-model-adapter "${ROOT_DIR}/images/puter-model-adapter"
  image puter-mcp "${ROOT_DIR}/images/puter-mcp"
fi

if [[ "${WITH_AIBRIX:-0}" == "1" ]]; then
  # AIBrix's ModelAdapter and PodAutoscaler controllers, for ModelPools on an aibrix ServingClass.
  log "14b/15: AIBrix ${AIBRIX_VERSION} (hack/kind/install-aibrix.sh)"
  "${ROOT_DIR}/hack/kind/install-aibrix.sh"
fi
log "15/15: deploy charts/agent-idp (operator, webhooks, CRDs, LiteLLM, metering, memory/pgvector, MinIO, workflow templates, sandbox pool, test doubles)"
# CRDs applied explicitly first: Helm's crds/ directory installs once on a release's first
# `helm install` and is deliberately never touched again by `helm upgrade` (a real Helm
# limitation, not a bug) — this keeps every rerun picking up CRD schema changes made this
# session, matching the old `make install`'s always-apply behavior.
kubectl apply -f "${CHART_DIR}/crds/"
# Only the digest-pinned ADK image is resolved at install time (install-kagent-v1.sh prints it).
chart_extra=(--set-string "kagent.adkImage=${KAGENT_ADK_IMAGE}")
[[ -n "${SANDBOX_EXEC_SUBSTRATE_IMAGE:-}" ]] && chart_extra+=(--set-string "sandboxService.substrateExecImage=${SANDBOX_EXEC_SUBSTRATE_IMAGE}")
if [[ "${TARGET}" == "gke" ]]; then
  for key in operator.image guardian.image agentWorkflow.image guardrails.nemo.image agentgateway.extProc.image \
    metering.usageIngest.image memory.mcp.image sandboxPool.harnessEcho.image testDoubles.mockllm.image \
    testDoubles.mockMCP.image testDoubles.mockUTCP.image testDoubles.mockBilling.image testDoubles.mockMultica.image \
    runtimeConnector.image sandboxService.image sandboxService.execImage; do
    chart_extra+=(--set-string "${key}.tag=${IMG_TAG}")
  done
  chart_extra+=(--set-string "operator.image.repository=${IMG_PREFIX}/controller"
    --set-string "guardian.image.repository=${IMG_PREFIX}/guardian"
    --set-string "agentWorkflow.image.repository=${IMG_PREFIX}/a2acaller"
    --set-string "guardrails.nemo.image.repository=${IMG_PREFIX}/nemo-shim"
    --set-string "agentgateway.extProc.image.repository=${IMG_PREFIX}/gateway-extproc"
    --set-string "metering.usageIngest.image.repository=${IMG_PREFIX}/usage-ingest"
    --set-string "memory.mcp.image.repository=${IMG_PREFIX}/memory-mcp"
    --set-string "sandboxPool.harnessEcho.image.repository=${IMG_PREFIX}/harness-echo"
    --set-string "testDoubles.mockllm.image.repository=${IMG_PREFIX}/mockllm"
    --set-string "testDoubles.mockMCP.image.repository=${IMG_PREFIX}/mock-mcp"
    --set-string "testDoubles.mockUTCP.image.repository=${IMG_PREFIX}/mock-utcp"
    --set-string "testDoubles.mockBilling.image.repository=${IMG_PREFIX}/mock-billing"
    --set-string "testDoubles.mockMultica.image.repository=${IMG_PREFIX}/mock-multica"
    --set-string "runtimeConnector.image.repository=${IMG_PREFIX}/connector"
    --set-string "sandboxService.image.repository=${IMG_PREFIX}/sandbox-server"
    --set-string "sandboxService.execImage.repository=${IMG_PREFIX}/sandbox-exec"
    --set-string "workflowTemplates.onboardImage=${IMG_PREFIX}/model-onboard:${IMG_TAG}"
    --set-string "workflowTemplates.openrl.serverImage=${IMG_PREFIX}/openrl-server:${IMG_TAG}")
fi
if [[ "${TARGET}" == "gke" ]]; then
  # GKE Dataplane V2 serves no CiliumNetworkPolicy: the API-server allowance is a plain NetworkPolicy
  # to the control plane's endpoint IPs.
  i=0
  for ip in $(kubectl get endpointslices -n default -l kubernetes.io/service-name=kubernetes -o jsonpath='{.items[*].endpoints[*].addresses[*]}'); do
    chart_extra+=(--set-string "networkPolicy.apiServerEgress.cidrs[${i}]=${ip}/32")
    i=$((i + 1))
  done
  chart_extra+=(--set-string networkPolicy.apiServerEgress.mode=cidr)
  # GKE reserves RuntimeClass "gvisor" for GKE Sandbox nodes; this lane has none, so the dev
  # profile's runc stand-in gets its own name and the operator maps sandbox.runtime=gvisor to it.
  chart_extra+=(--set-string sandboxPool.runtimeClass.dummyName=agentidp-dev-runc)
else
  # kind runs real gVisor (step 1b): RuntimeClass "gvisor" is created below, not the chart's runc
  # stand-in.
  chart_extra+=(--set sandboxPool.runtimeClass.installDummy=false)
fi
if [[ "${WITH_KAI:-0}" == "1" ]]; then
  # Serving pods on KAI in place of Volcano (dev-values turns Volcano on).
  chart_extra+=(--set kai.enabled=true --set volcano.enabled=false)
fi
if [[ "${WITH_PUTER:-0}" == "1" ]]; then
  # Puter signs users in through Dex: a confidential client, its secret beside Dex, made once.
  if ! kubectl -n "${AGENTIDP_NAMESPACE}" get secret puter-dex-client >/dev/null 2>&1; then
    kubectl -n "${AGENTIDP_NAMESPACE}" create secret generic puter-dex-client --from-literal=client-secret="$(openssl rand -hex 24)"
  fi
  puter_origin="${PUTER_PROTOCOL:-http}://${PUTER_DOMAIN:-puter.localhost}:${PUTER_PUBLIC_PORT:-8080}"
  chart_extra+=(--set-json "dex.extraClients=[{\"id\":\"puter\",\"name\":\"Puter\",\"secretRef\":{\"name\":\"puter-dex-client\"},\"redirectURIs\":[\"${puter_origin}/auth/oidc/callback/login\",\"${puter_origin}/auth/oidc/callback/signup\"],\"fromNamespaces\":[\"${PUTER_NAMESPACE:-puter}\"]}]")
fi
# shellcheck disable=SC2206
chart_extra+=(${CHART_EXTRA_ARGS:-})
if [[ "${TARGET}" != "gke" ]]; then
  # Before the chart: Helm 4's --wait also waits for our SandboxClass "gvisor", which is Ready only
  # once this RuntimeClass exists.
  # A RuntimeClass's handler is immutable: one left by an earlier bootstrap's runc stand-in goes.
  if [[ "$(kubectl get runtimeclass gvisor -o jsonpath='{.handler}' 2>/dev/null)" != "runsc" ]]; then
    kubectl delete runtimeclass gvisor --ignore-not-found
  fi
  kubectl apply -f - <<'RCEOF'
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: gvisor
handler: runsc
RCEOF
fi
helm upgrade --install agentidp "${CHART_DIR}" \
  -n "${AGENTIDP_NAMESPACE}" --create-namespace \
  -f "${CHART_DIR}/dev-values.yaml" "${chart_extra[@]}" \
  --wait --timeout 5m
# The image tags above are floating ":dev" tags reused on every rerun — `helm upgrade` sees
# an unchanged Deployment spec and skips the rollout even though `kind load` just replaced
# the tag's underlying image on every node, so a rerun would otherwise keep the OLD binaries
# running (a real gotcha hit while building M5's sandbox adapter). Force a restart on every
# Deployment built from one of our own floating-tag images so a rerun always ends up running
# what was just built.
for dep in agentidp-controller-manager agentidp-gateway-extproc usage-ingest mockllm mock-mcp mock-utcp mock-billing mock-multica memory-mcp; do
  kubectl -n "${AGENTIDP_NAMESPACE}" rollout restart "deployment/${dep}"
  kubectl -n "${AGENTIDP_NAMESPACE}" rollout status "deployment/${dep}" --timeout=120s
done

# GOTCHA (verified live, Aug 2026): quick-start-minimal's own default artifactRepository
# config points at a fictional `plugin: {name: test}` driver that isn't installed anywhere
# — any template using outputs.parameters[].valueFrom.path (which is implemented via the
# artifact system even for small values) fails with "artifact driver test not found". Point
# it at our chart's MinIO instead. Deliberately left OUT of charts/agent-idp itself (see
# that chart's values.yaml minio.bucket comment) — it patches Argo's own release/namespace,
# a cross-release write this script is a more honest place for than a Helm hook. The
# credential Secret lives in agentidp-pipelines, not agentidp-system: Argo resolves an
# artifact repository's accessKeySecret/secretKeySecret in the *workflow's* own namespace,
# and every Workflow this operator submits runs in agentidp-pipelines (created by the chart).
kubectl create secret generic minio-artifact-cred -n agentidp-pipelines \
  --from-literal=accesskey=minioadmin --from-literal=secretkey=minioadmin123 \
  --dry-run=client -o yaml | kubectl apply -f -
kubectl patch configmap workflow-controller-configmap -n argo --type merge -p "$(cat <<EOF
{"data":{"instanceID":"agentidp","artifactRepository":"archiveLogs: true\ns3:\n  bucket: models\n  endpoint: minio.${AGENTIDP_NAMESPACE}.svc.cluster.local:9000\n  insecure: true\n  accessKeySecret:\n    name: minio-artifact-cred\n    key: accesskey\n  secretKeySecret:\n    name: minio-artifact-cred\n    key: secretkey\n"}}
EOF
)"
kubectl -n argo rollout restart deployment/workflow-controller
kubectl -n argo rollout status deployment/workflow-controller --timeout=60s

if [[ "${WITH_KFP:-0}" == "1" ]]; then
  # Kubeflow Pipelines beside the platform's Argo, for ModelBuilds on a kubeflow-pipelines
  # PipelineClass; after the chart, whose model-store Secret it copies.
  log "15b/15: Kubeflow Pipelines ${KFP_VERSION} (hack/kind/install-kfp.sh)"
  "${ROOT_DIR}/hack/kind/install-kfp.sh"
fi

if [[ "${WITH_KUBEVIRT:-0}" == "1" ]]; then
  # KubeVirt and the KubeVirt sandbox provider, for an external SandboxClass (M64): by emulation on
  # x86_64 nodes without /dev/kvm; on arm64 it needs KVM and refuses otherwise.
  log "15c/15: KubeVirt ${KUBEVIRT_VERSION} and the KubeVirt sandbox provider (hack/kind/install-kubevirt.sh)"
  "${ROOT_DIR}/hack/kind/install-kubevirt.sh"
fi

if [[ "${WITH_PUTER:-0}" == "1" ]]; then
  # Puter beside the platform (docs/guides/puter.md): upstream's image, its AI on the platform's
  # models, sign-in through Dex.
  log "15d/15: Puter ${PUTER_VERSION} (hack/puter/install.sh)"
  "${ROOT_DIR}/hack/puter/install.sh"
fi

log "done. Try: kubectl apply -f ${ROOT_DIR}/config/samples/platform_v1alpha1_managedagent.yaml"
log "NOTE: pick a model name that doesn't collide with a vendor pattern (e.g. \"mockllm\", not \"claude-*\"/\"gpt-*\") — see pkg/kagent/modelconfig_builder.go's GOTCHA note."
