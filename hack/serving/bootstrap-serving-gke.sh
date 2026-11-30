#!/usr/bin/env bash
# M8b live GKE lane: real tokens from BOTH Standalone serving engines (vLLM and SGLang) on one
# NVIDIA L4, which the kind lane cannot give — SGLang publishes no arm64 CPU image, and the
# whole point of an engine choice is GPU serving.
#
# What it builds (all throwaway, all in ${ZONE}):
#   1. a zonal GKE cluster with a one-node e2-standard-2 default pool (operator, cert-manager);
#   2. a one-node SPOT g2-standard-4 + 1×L4 node pool with GKE-managed drivers — Spot because
#      the project's on-demand L4 quota is 0 everywhere and its preemptible L4 quota is 3 in
#      us-central1 only, capped by GPUS_ALL_REGIONS=1 (checked 2026-09-22): exactly one GPU;
#   3. cert-manager, our CRDs and the operator (amd64 image, pushed beforehand — see below),
#      with VLLM_STANDALONE_IMAGE pointed at vLLM's GPU build and SGLANG_STANDALONE_IMAGE at
#      SGLang's CUDA build;
#   4. Prometheus and KEDA, for a pool that scales on its queue (autoscaling.metric QueueDepth).
#
# Then run the M8 nightly spec once per engine (they share the single GPU, so sequentially —
# the spec creates and the namespace teardown deletes the pool each time):
#
#   export KUBECONFIG=<lane kubeconfig>   # printed at the end
#   E2E_SERVING_ENGINE=vllm   E2E_SERVING_ACCELERATOR=gpu-l4 E2E_SKIP_MANAGER_BUILD=true \
#     go test -tags=e2e ./test/e2e/ -ginkgo.focus="M8:.*nightly"
#   E2E_SERVING_ENGINE=sglang E2E_SERVING_ACCELERATOR=gpu-l4 E2E_SKIP_MANAGER_BUILD=true \
#     go test -tags=e2e ./test/e2e/ -ginkgo.focus="M8:.*nightly"
#
# and queue-depth scaling on the GPU engine (with one GPU the second replica cannot schedule, so
# the spec checks KEDA's decision and the Pending replica instead of a second serving one):
#
#   E2E_SERVING_ACCELERATOR=gpu-l4 E2E_SKIP_MANAGER_BUILD=true go test -tags=e2e ./test/e2e/ -ginkgo.focus="M37b:"
#
# Disks (found live 2026-09-23): the project's us-central1 SSD_TOTAL_GB quota (250 GB) was already
# over-consumed by unrelated workloads, so the first attempt failed creating the default pool's
# pd-balanced boot disk. Neither pool may use pd-balanced/pd-ssd here: the default pool boots from
# pd-standard (DISKS_TOTAL_GB quota, plenty free) and the G2 node from Hyperdisk Balanced, which is
# metered separately (G2 does not support pd-standard). Override with DEFAULT_DISK_TYPE/GPU_DISK_TYPE.
#
# Addresses (found live 2026-09-23): us-central1's IN_USE_ADDRESSES quota is 4 with 3 taken by
# unrelated workloads, and every GKE node takes an external address by default. So the cluster
# runs PRIVATE nodes (no external IPs) behind a Cloud NAT created here for the lane (one
# auto-allocated address, the one that still fits); the control-plane endpoint stays public so
# kubectl works from the workstation. teardown-serving-gke.sh removes the NAT and router too.
# GKE 1.35 turns authorized networks ON for a private-nodes cluster with an EMPTY allowlist,
# which made the public endpoint unreachable from the workstation (dial timeout, found live):
# the workstation's public IP is allowlisted at create time (AUTHORIZED_CIDR overrides it: behind a
# VPN whose exit address rotates, pass its range, e.g. a /24, or kubectl times out mid-lane).
#
# Prerequisites: gcloud logged in (this script never authenticates), the operator image
# cross-built and pushed: docker buildx build --platform=linux/amd64 --push -t "${IMAGE_REPO}:${IMAGE_TAG}" .
# (The serving profile builds and pushes the onboarding image itself.)
# Delete the cluster when done (hack/serving/teardown-serving-gke.sh); nothing here does that.
#
# SAFETY: every kubectl/helm call uses --kubeconfig "${LANE_KUBECONFIG}", a fresh file holding
# only this cluster. The ambient kubeconfig is never read.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
source "${ROOT_DIR}/hack/versions.env"
PROJECT="${PROJECT:?set PROJECT to the GCP project for the lane}"
ZONE="${ZONE:-us-central1-a}"
CLUSTER="${CLUSTER:-aidp-m8-l4}"
IMAGE_REPO="${IMAGE_REPO:-us-central1-docker.pkg.dev/${PROJECT}/aidp-lane/controller}"
IMAGE_TAG="${IMAGE_TAG:-m8b}"
LANE_KUBECONFIG="${LANE_KUBECONFIG:-${TMPDIR:-/tmp}/agentidp-serving-gke.kubeconfig}"
DEFAULT_DISK_TYPE="${DEFAULT_DISK_TYPE:-pd-standard}"
GPU_DISK_TYPE="${GPU_DISK_TYPE:-hyperdisk-balanced}"
CHART_DIR="${ROOT_DIR}/charts/agent-idp"
NS=agentidp-system
# PLATFORM=full (the closing lane) stands the WHOLE dev platform up on this cluster — gateway,
# LiteLLM, metering, sandboxes, kagent 1.0 on Substrate, test doubles — through
# hack/kind/bootstrap.sh's GKE target, so the kind gates (M4b, M26, M9, M8's GPU nightly, M20c)
# run unchanged against real cloud infrastructure. It sizes the default pool for that (two
# e2-standard-4), turns on Dataplane V2 for NetworkPolicy, and implies WITH_SUBSTRATE. Our images
# are cross-built and pushed to IMAGE_REGISTRY by the bootstrap itself.
PLATFORM="${PLATFORM:-serving}"
IMAGE_REGISTRY="${IMAGE_REGISTRY:-us-central1-docker.pkg.dev/${PROJECT}/aidp-lane}"
if [[ "${PLATFORM}" == "full" ]]; then
  WITH_SUBSTRATE=1
  DEFAULT_MACHINE_TYPE="${DEFAULT_MACHINE_TYPE:-e2-standard-4}"
  DEFAULT_NODES="${DEFAULT_NODES:-2}"
  PLATFORM_CLUSTER_FLAGS=(--enable-dataplane-v2)
else
  DEFAULT_MACHINE_TYPE="${DEFAULT_MACHINE_TYPE:-e2-standard-2}"
  # GPU_MODE=kai adds the GPU Operator and KAI, WITH_NIM the NIM Operator: one e2-standard-2 runs
  # out of CPU for them (found 2026-11-28, KEDA stayed Pending at 96% requested).
  if [[ "${GPU_MODE:-whole}" == "kai" || "${WITH_NIM:-0}" == "1" ]]; then
    DEFAULT_NODES="${DEFAULT_NODES:-2}"
  fi
  DEFAULT_NODES="${DEFAULT_NODES:-1}"
  PLATFORM_CLUSTER_FLAGS=()
fi

log() { printf '\n==> %s\n' "$*"; }
kc() { kubectl --kubeconfig "${LANE_KUBECONFIG}" "$@"; }
# manifest URL: a release manifest downloaded with retries into a cache (as hack/kind/bootstrap.sh).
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

REGION="${ZONE%-*}"
NAT_ROUTER="${NAT_ROUTER:-${CLUSTER}-nat-router}"
NAT_NAME="${NAT_NAME:-${CLUSTER}-nat}"

log "0/5: Cloud NAT ${NAT_NAME} in ${REGION}, so private nodes can pull images and models"
# A region's network takes one NAT for all its subnets: another lane's (a GCE lane VM's
# agentidp-lane-nat, found 2026-11-29) already serves this cluster's nodes, and a second is refused.
shared_nat="$(gcloud compute routers list --regions "${REGION}" --project "${PROJECT}" --filter network:default --format 'value(name)' 2>/dev/null |
  while read -r router; do
    gcloud compute routers nats list --router "${router}" --region "${REGION}" --project "${PROJECT}" \
      --format 'value(name,sourceSubnetworkIpRangesToNat)' 2>/dev/null | awk -v r="${router}" '$2 == "ALL_SUBNETWORKS_ALL_IP_RANGES" && $1 != "'"${NAT_NAME}"'" {print r "/" $1}'
  done | head -1)"
if [[ -n "${shared_nat}" ]]; then
  echo "using the region's existing NAT ${shared_nat} (it serves every subnet); teardown leaves it to its owner"
else
  if ! gcloud compute routers describe "${NAT_ROUTER}" --region "${REGION}" --project "${PROJECT}" >/dev/null 2>&1; then
    gcloud compute routers create "${NAT_ROUTER}" --network default --region "${REGION}" --project "${PROJECT}" --quiet
  fi
  if ! gcloud compute routers nats describe "${NAT_NAME}" --router "${NAT_ROUTER}" --region "${REGION}" --project "${PROJECT}" >/dev/null 2>&1; then
    gcloud compute routers nats create "${NAT_NAME}" --router "${NAT_ROUTER}" --region "${REGION}" --project "${PROJECT}" \
      --auto-allocate-nat-external-ips --nat-all-subnet-ip-ranges --quiet
  fi
fi

# WITH_POD_SNAPSHOTS=1 (sandbox.hibernation=Snapshot, M5d): GKE Pod Snapshots checkpoint a GKE
# Sandbox (gVisor) pod's memory to Cloud Storage. The cluster is created with Pod Snapshots and
# Workload Identity (snapshots are written with the snapshotted pod's own KSA); a one-node GKE
# Sandbox pool on N2 (snapshots refuse E2) carries the sandbox pods; a bucket in the cluster's
# region with hierarchical namespace and no soft delete holds the images. IAM is granted on the
# bucket only — never the project — to each namespace in SNAPSHOT_NAMESPACES (every KSA in it)
# and to GKE's service agent (which deletes images when a PodSnapshot is deleted), so deleting
# the bucket (teardown) removes every grant with it. The chart's sandboxSnapshots values point at
# the bucket and the stand-in runc RuntimeClass is off: sandbox pods run the real gvisor class.
# Quota: the platform node takes 6 vCPUs and the gVisor node 2 — 8 of CPUS_ALL_REGIONS.
POD_SNAPSHOT_CLUSTER_FLAGS=()
SNAPSHOT_BUCKET="${SNAPSHOT_BUCKET:-${PROJECT}-${CLUSTER}-snapshots}"
if [[ "${WITH_POD_SNAPSHOTS:-0}" == "1" ]]; then
  POD_SNAPSHOT_CLUSTER_FLAGS=(--enable-pod-snapshots --workload-pool="${PROJECT}.svc.id.goog" --workload-metadata=GKE_METADATA)
fi

# Part 1 S7: WITH_SUBSTRATE=1 also runs kagent 1.0 on Agent Substrate here, which needs the
# PodCertificateRequest and ClusterTrustBundle APIs — unstable on GKE, so they are enabled when
# the cluster is created (an existing cluster without them stops the lane at step 4b).
# WITH_FILESTORE=1 (M61c): GKE's Filestore CSI driver, whose standard-rwx StorageClass gives
# ReadWriteMany volumes, for a KV cache shared across replicas and machines. Each claim is a
# Filestore instance (Basic HDD, 1 TiB at least, about US$0.22 an hour); teardown deletes it.
FILESTORE_CLUSTER_FLAGS=()
if [[ "${WITH_FILESTORE:-0}" == "1" ]]; then
  FILESTORE_CLUSTER_FLAGS=(--addons GcpFilestoreCsiDriver)
fi
SUBSTRATE_CLUSTER_FLAGS=()
if [[ "${WITH_SUBSTRATE:-0}" == "1" ]]; then
  SUBSTRATE_CLUSTER_FLAGS=(--enable-kubernetes-unstable-apis=certificates.k8s.io/v1beta1/podcertificaterequests,certificates.k8s.io/v1beta1/clustertrustbundles)
fi

log "1/5: cluster ${CLUSTER} in ${ZONE} (${DEFAULT_NODES}x ${DEFAULT_MACHINE_TYPE} default pool, private nodes)"
if ! gcloud container clusters describe "${CLUSTER}" --zone "${ZONE}" --project "${PROJECT}" >/dev/null 2>&1; then
  # create writes the cluster's credentials into $KUBECONFIG and makes them current: the lane's
  # file, never the ambient ~/.kube/config (found 2026-11-28: it became the default context).
  KUBECONFIG="${LANE_KUBECONFIG}" gcloud container clusters create "${CLUSTER}" --zone "${ZONE}" --project "${PROJECT}" \
    --release-channel regular --num-nodes "${DEFAULT_NODES}" --machine-type "${DEFAULT_MACHINE_TYPE}" --disk-size 50 --disk-type "${DEFAULT_DISK_TYPE}" \
    ${PLATFORM_CLUSTER_FLAGS[@]+"${PLATFORM_CLUSTER_FLAGS[@]}"} \
    --enable-ip-alias --enable-private-nodes --master-ipv4-cidr "${MASTER_CIDR:-172.16.8.0/28}" \
    --enable-master-authorized-networks --master-authorized-networks "${AUTHORIZED_CIDR:-$(curl -fsS -m 10 https://ifconfig.me)/32}" \
    --no-enable-basic-auth ${SUBSTRATE_CLUSTER_FLAGS[@]+"${SUBSTRATE_CLUSTER_FLAGS[@]}"} \
    ${POD_SNAPSHOT_CLUSTER_FLAGS[@]+"${POD_SNAPSHOT_CLUSTER_FLAGS[@]}"} \
    ${FILESTORE_CLUSTER_FLAGS[@]+"${FILESTORE_CLUSTER_FLAGS[@]}"} --quiet
elif [[ "${WITH_FILESTORE:-0}" == "1" ]]; then
  gcloud container clusters update "${CLUSTER}" --zone "${ZONE}" --project "${PROJECT}" --update-addons GcpFilestoreCsiDriver=ENABLED --quiet
fi

SNAPSHOT_VALUES=()
if [[ "${WITH_POD_SNAPSHOTS:-0}" == "1" ]]; then
  log "2b/5: GKE Sandbox node pool snap-gvisor (${SNAPSHOT_MACHINE_TYPE:-n2-standard-2}) and snapshot bucket gs://${SNAPSHOT_BUCKET}"
  if ! gcloud container node-pools describe snap-gvisor --cluster "${CLUSTER}" --zone "${ZONE}" --project "${PROJECT}" >/dev/null 2>&1; then
    gcloud container node-pools create snap-gvisor --cluster "${CLUSTER}" --zone "${ZONE}" --project "${PROJECT}" \
      --machine-type "${SNAPSHOT_MACHINE_TYPE:-n2-standard-2}" --sandbox type=gvisor --workload-metadata=GKE_METADATA \
      --num-nodes 1 --disk-size 50 --disk-type "${DEFAULT_DISK_TYPE}" --quiet
  fi
  if ! gcloud storage buckets describe "gs://${SNAPSHOT_BUCKET}" --project "${PROJECT}" >/dev/null 2>&1; then
    gcloud storage buckets create "gs://${SNAPSHOT_BUCKET}" --project "${PROJECT}" --location "${REGION}" \
      --uniform-bucket-level-access --enable-hierarchical-namespace --soft-delete-duration=0 --quiet
  fi
  project_number="$(gcloud projects describe "${PROJECT}" --format='value(projectNumber)')"
  for ns in ${SNAPSHOT_NAMESPACES:-e2e-m5d}; do
    member="principalSet://iam.googleapis.com/projects/${project_number}/locations/global/workloadIdentityPools/${PROJECT}.svc.id.goog/namespace/${ns}"
    for role in roles/storage.bucketViewer roles/storage.objectUser; do
      gcloud storage buckets add-iam-policy-binding "gs://${SNAPSHOT_BUCKET}" --member "${member}" --role "${role}" --quiet >/dev/null
    done
  done
  gcloud storage buckets add-iam-policy-binding "gs://${SNAPSHOT_BUCKET}" \
    --member "serviceAccount:service-${project_number}@container-engine-robot.iam.gserviceaccount.com" --role roles/storage.objectUser --quiet >/dev/null
  SNAPSHOT_VALUES=(--set sandboxSnapshots.enabled=true --set-string "sandboxSnapshots.bucket=${SNAPSHOT_BUCKET}"
    --set-string "sandboxSnapshots.path=${CLUSTER}" --set sandboxPool.runtimeClass.installDummy=false)
fi

# KAITO on the full platform gets a node of its own: the platform alone requests ~94% of the
# 6-vCPU default node (Milvus, Presidio and Substrate's Postgres joined it after the closing
# lane), so the RAG service pod (500m) sat Pending and M20c timed out (found live, 2026-09-27).
# One e2-standard-2 — 2 more of CPUS_ALL_REGIONS; KAITO_MACHINE_TYPE overrides.
if [[ "${WITH_KAITO:-0}" == "1" && "${PLATFORM}" == "full" ]]; then
  log "2c/5: node pool kaito (${KAITO_MACHINE_TYPE:-e2-standard-2}) for the RAG engines"
  if ! gcloud container node-pools describe kaito --cluster "${CLUSTER}" --zone "${ZONE}" --project "${PROJECT}" >/dev/null 2>&1; then
    gcloud container node-pools create kaito --cluster "${CLUSTER}" --zone "${ZONE}" --project "${PROJECT}" \
      --machine-type "${KAITO_MACHINE_TYPE:-e2-standard-2}" --num-nodes 1 --disk-size 50 --disk-type "${DEFAULT_DISK_TYPE}" --quiet
  fi
fi

# WITH_GVISOR=1 adds a GKE Sandbox (gVisor) node pool, so sandboxes run under GKE's real gvisor
# RuntimeClass rather than the dev profile's runc stand-in (M44, M53's agent-sandbox class). N2,
# as GKE Sandbox refuses E2's shared-core types; 2 more of CPUS_ALL_REGIONS.
if [[ "${WITH_GVISOR:-0}" == "1" ]]; then
  log "2f/5: GKE Sandbox node pool gvisor (${GVISOR_MACHINE_TYPE:-n2-standard-2})"
  if ! gcloud container node-pools describe gvisor --cluster "${CLUSTER}" --zone "${ZONE}" --project "${PROJECT}" >/dev/null 2>&1; then
    gcloud container node-pools create gvisor --cluster "${CLUSTER}" --zone "${ZONE}" --project "${PROJECT}" \
      --machine-type "${GVISOR_MACHINE_TYPE:-n2-standard-2}" --sandbox type=gvisor \
      --num-nodes 1 --disk-size 50 --disk-type "${DEFAULT_DISK_TYPE}" --quiet
  fi
  SNAPSHOT_VALUES+=(--set sandboxPool.runtimeClass.installDummy=false)
fi

# WITH_KVM=1 adds a node pool with nested virtualization, so /dev/kvm exists and Agent Substrate's
# atelet advertises ate.dev/kvm there: the microvm SandboxClass (M53) runs on it. N2, since E2 has no
# nested virtualization; the flag can only be set when a pool is created. 2 more of CPUS_ALL_REGIONS.
if [[ "${WITH_KVM:-0}" == "1" ]]; then
  log "2d/5: node pool kvm (${KVM_MACHINE_TYPE:-n2-standard-2}, nested virtualization)"
  if ! gcloud container node-pools describe kvm --cluster "${CLUSTER}" --zone "${ZONE}" --project "${PROJECT}" >/dev/null 2>&1; then
    gcloud container node-pools create kvm --cluster "${CLUSTER}" --zone "${ZONE}" --project "${PROJECT}" \
      --machine-type "${KVM_MACHINE_TYPE:-n2-standard-2}" --enable-nested-virtualization --node-labels nested-virtualization=enabled \
      --num-nodes 1 --disk-size 50 --disk-type "${DEFAULT_DISK_TYPE}" --quiet
  fi
fi

# GPU_MODE (M56) is what the L4 pool offers: whole (the device plugin, one pod per GPU), timeslice
# or mps (GKE's gpu-sharing-strategy, two clients per GPU), dra (GKE's device plugin off, NVIDIA's
# driver and DRA driver installed below, the operator at gpuAllocation dra), or kai (M66b: GKE's
# device plugin off, GKE's driver and NVIDIA's GPU Operator with CDI, KAI Scheduler sharing whole
# GPUs, the operator at kai.enabled). A pool's sharing is fixed at creation: to switch modes,
# delete the l4-spot pool and rerun.
GPU_MODE="${GPU_MODE:-whole}"
case "${GPU_MODE}" in
  whole) GPU_ACCELERATOR="type=nvidia-l4,count=1,gpu-driver-version=default"; GPU_POOL_FLAGS=() ;;
  timeslice) GPU_ACCELERATOR="type=nvidia-l4,count=1,gpu-driver-version=default,gpu-sharing-strategy=time-sharing,max-shared-clients-per-gpu=2"; GPU_POOL_FLAGS=() ;;
  mps) GPU_ACCELERATOR="type=nvidia-l4,count=1,gpu-driver-version=default,gpu-sharing-strategy=mps,max-shared-clients-per-gpu=2"; GPU_POOL_FLAGS=() ;;
  dra|kai) GPU_ACCELERATOR="type=nvidia-l4,count=1,gpu-driver-version=disabled"
       GPU_POOL_FLAGS=(--node-labels "gke-no-default-nvidia-gpu-device-plugin=true,nvidia.com/gpu.present=true") ;;
  *) echo "GPU_MODE must be whole, timeslice, mps, dra or kai" >&2; exit 1 ;;
esac
# The sharing modes put two serving pods on the one GPU node, each asking 2 CPU and 8 GiB (vLLM's
# container, a NIM's): a g2-standard-4 holds one (M66b's half-GPU pools stayed Pending on CPU and
# memory, 2026-11-29). They get a g2-standard-8.
case "${GPU_MODE}" in
  timeslice|mps|kai) GPU_MACHINE_TYPE="${GPU_MACHINE_TYPE:-g2-standard-8}" ;;
esac

# NO_GPU=1 skips the L4 pool (the closing lane's platform phase: CPUS_ALL_REGIONS leaves 6 vCPUs,
# and the G2 node alone takes 4 of them, so the platform and the GPU run as two lanes in turn).
if [[ "${NO_GPU:-0}" != "1" ]]; then
log "2/5: Spot L4 node pool"
if ! gcloud container node-pools describe l4-spot --cluster "${CLUSTER}" --zone "${ZONE}" --project "${PROJECT}" >/dev/null 2>&1; then
  gcloud container node-pools create l4-spot --cluster "${CLUSTER}" --zone "${ZONE}" --project "${PROJECT}" \
    --machine-type "${GPU_MACHINE_TYPE:-g2-standard-4}" --accelerator "${GPU_ACCELERATOR}" ${GPU_POOL_FLAGS[@]+"${GPU_POOL_FLAGS[@]}"} \
    --num-nodes 1 --spot --disk-size 100 --disk-type "${GPU_DISK_TYPE}" --quiet
fi
fi

log "3/5: kubeconfig ${LANE_KUBECONFIG}"
rm -f "${LANE_KUBECONFIG}"
KUBECONFIG="${LANE_KUBECONFIG}" gcloud container clusters get-credentials "${CLUSTER}" --zone "${ZONE}" --project "${PROJECT}" >/dev/null
kc get nodes -o wide
# Default StorageClass → pd-standard (found planning the closing lane, 2026-09-26): GKE's default
# standard-rwo provisions pd-balanced, which counts against SSD_TOTAL_GB — already over its limit in
# us-central1 by unrelated workloads — so every PVC here would fail to provision. "standard" is
# pd-standard (DISKS_TOTAL_GB, plenty free). A cluster-local change on the throwaway lane cluster.
kc annotate storageclass standard-rwo storageclass.kubernetes.io/is-default-class=false --overwrite >/dev/null
kc annotate storageclass standard storageclass.kubernetes.io/is-default-class=true --overwrite >/dev/null
GPU_VALUES=()
# GPU_MODE=kai: KAI shares a GPU by reserving it whole and pointing the sharing pods at it through
# NVIDIA's container toolkit, which GKE's device plugin does not provide. NVIDIA's GKE recipe: GKE's
# driver installer, then the GPU Operator without its driver, on CDI, its toolkit in GKE's writable
# /home/kubernetes/bin/nvidia, reading containerd's config from its file (GKE 1.33+). GKE admits
# system-*-critical priority only under a ResourceQuota that names it. Then KAI, its shared pods on
# the Operator's nvidia RuntimeClass: KAI v0.19 hands a share its GPU through NVIDIA_VISIBLE_DEVICES,
# which only NVIDIA's runtime acts on (with no runtime class the pod saw no GPU: "Failed to infer
# device type", found 2026-11-28). KAI_GPU_SHARING_MODE=HamiCore (the default) caps each share's GPU
# memory at its share: KAI sets the limit, and kai-resource-isolator preloads HAMi-core into the pod
# to enforce it. COS's /usr is read-only, so its library goes under the driver's directory, which
# GKE's installer mounts exec (the chart's one path setting, containerVgpuMount, is the host's and
# the container's: its hostInstallBase is unused at 1.1.0). NonMemoryEnforced leaves memory uncapped (KAI's default).
if [[ "${NO_GPU:-0}" != "1" && "${GPU_MODE}" == "kai" ]]; then
  log "2e/5: GKE's NVIDIA driver, GPU Operator ${GPU_OPERATOR_VERSION} (CDI), KAI Scheduler ${KAI_VERSION} (GPU sharing)"
  kc apply -f "${GKE_GPU_DRIVER_INSTALLER}" >/dev/null
  kc create namespace gpu-operator --dry-run=client -o yaml | kc apply -f - >/dev/null
  kc -n gpu-operator apply -f - >/dev/null <<'EOF'
apiVersion: v1
kind: ResourceQuota
metadata: {name: gpu-operator-quota}
spec:
  hard: {pods: 100}
  scopeSelector:
    matchExpressions:
    - {operator: In, scopeName: PriorityClass, values: [system-node-critical, system-cluster-critical]}
EOF
  helm upgrade --install gpu-operator gpu-operator --repo https://helm.ngc.nvidia.com/nvidia --version "${GPU_OPERATOR_VERSION}" \
    --kubeconfig "${LANE_KUBECONFIG}" -n gpu-operator \
    --set hostPaths.driverInstallDir=/home/kubernetes/bin/nvidia --set toolkit.installDir=/home/kubernetes/bin/nvidia \
    --set cdi.enabled=true --set cdi.default=true --set driver.enabled=false \
    --set 'toolkit.env[0].name=RUNTIME_CONFIG_SOURCE' --set-string 'toolkit.env[0].value=file' \
    --wait --timeout 15m
  KAI_GPU_SHARING_MODE="${KAI_GPU_SHARING_MODE:-HamiCore}"
  helm upgrade --install kai-scheduler oci://ghcr.io/kai-scheduler/kai-scheduler/kai-scheduler --version "${KAI_VERSION}" \
    --kubeconfig "${LANE_KUBECONFIG}" -n kai-scheduler --create-namespace \
    --set "global.gpuSharingMode=${KAI_GPU_SHARING_MODE}" --set-string admission.gpuFractionRuntimeClassName=nvidia \
    --wait --timeout 10m
  for _ in $(seq 60); do kc -n kai-scheduler get deployment kai-scheduler-default >/dev/null 2>&1 && break; sleep 5; done
  kc -n kai-scheduler wait --for=condition=Available deployment --all --timeout=600s
  if [[ "${KAI_GPU_SHARING_MODE}" == "HamiCore" ]]; then
    kc create namespace kai-resource-isolator --dry-run=client -o yaml | kc apply -f - >/dev/null
    kc -n kai-resource-isolator apply -f - >/dev/null <<'EOF'
apiVersion: v1
kind: ResourceQuota
metadata: {name: critical-pods}
spec:
  hard: {pods: 100}
  scopeSelector:
    matchExpressions:
    - {operator: In, scopeName: PriorityClass, values: [system-node-critical, system-cluster-critical]}
EOF
    helm upgrade --install kai-resource-isolator oci://docker.io/projecthami/kai-resource-isolator \
      --version "${KAI_RESOURCE_ISOLATOR_VERSION}" --kubeconfig "${LANE_KUBECONFIG}" -n kai-resource-isolator \
      --set paths.containerVgpuMount=/home/kubernetes/bin/nvidia/vgpu --wait --timeout 10m
  fi
  GPU_VALUES=(--set kai.enabled=true --set-string "kai.gpuSharingMode=${KAI_GPU_SHARING_MODE}")
fi
if [[ "${NO_GPU:-0}" != "1" && "${GPU_MODE}" == "dra" ]]; then
  log "2e/5: NVIDIA driver (GKE's installer) and NVIDIA's DRA driver ${NVIDIA_DRA_DRIVER_VERSION}"
  kc apply -f "${GKE_GPU_DRIVER_INSTALLER}" >/dev/null
  # GKE admits system-*-critical priority only in kube-system (or with a ResourceQuota), hence "".
  helm upgrade --install nvidia-dra-driver-gpu oci://registry.k8s.io/dra-driver-nvidia/charts/dra-driver-nvidia-gpu --kubeconfig "${LANE_KUBECONFIG}" \
    --version "${NVIDIA_DRA_DRIVER_VERSION}" -n nvidia-dra-driver-gpu --create-namespace \
    --set nvidiaDriverRoot=/home/kubernetes/bin/nvidia/ --set gpuResourcesEnabledOverride=true \
    --set resources.computeDomains.enabled=false --set kubeletPlugin.priorityClassName="" --set controller.priorityClassName="" \
    --set 'kubeletPlugin.tolerations[0].key=nvidia.com/gpu' --set 'kubeletPlugin.tolerations[0].operator=Exists' \
    --set 'kubeletPlugin.tolerations[0].effect=NoSchedule' --wait --timeout 10m
  log "waiting for a ResourceSlice to publish the L4 (the driver installer takes most of it)"
  for _ in $(seq 1 150); do
    kc get resourceslices -o jsonpath='{range .items[*].spec.devices[*]}{.attributes.productName.string}{"\n"}{end}' 2>/dev/null | grep -q 'NVIDIA L4' && break
    sleep 10
  done
  kc get resourceslices -o jsonpath='{range .items[*].spec.devices[*]}{.attributes.productName.string}{"\n"}{end}' | grep -q 'NVIDIA L4' \
    || { echo "no ResourceSlice publishes an NVIDIA L4 after 25 minutes" >&2; exit 1; }
  GPU_VALUES=(--set-string operator.env.gpuAllocation=dra)
elif [[ "${NO_GPU:-0}" != "1" ]]; then
log "waiting for the GPU node to advertise nvidia.com/gpu"
for _ in $(seq 1 60); do
  gpus="$(kc get nodes -o jsonpath='{range .items[*]}{.status.allocatable.nvidia\.com/gpu}{"\n"}{end}' | grep -c '^[1-9]' || true)"
  [[ "${gpus}" -ge 1 ]] && break
  sleep 10
done
[[ "${gpus}" -ge 1 ]] || { echo "no node advertises nvidia.com/gpu after 10 minutes (driver install failed?)" >&2; exit 1; }
fi

# KAITO (row 2, M20c): WITH_KAITO=1 installs the ragengine controller (see the note at step 4b).
install_kaito() {
  KAITO_VALUES=()
  if [[ "${WITH_KAITO:-0}" == "1" ]]; then
    log "4b/5: KAITO ragengine ${KAITO_VERSION}"
    helm repo add kaito https://kaito-project.github.io/kaito/charts/kaito >/dev/null 2>&1 || true
    helm repo update kaito >/dev/null
    helm upgrade --install kaito-ragengine kaito/ragengine --kubeconfig "${LANE_KUBECONFIG}" \
      -n kaito-ragengine --create-namespace --version "${KAITO_VERSION#v}" --wait --timeout 10m
    KAITO_VALUES=(--set memory.kaitoRAG.enabled=true)
  fi
}

if [[ "${PLATFORM}" == "full" ]]; then
  install_kaito
  log "4-5/5: the full platform via hack/kind/bootstrap.sh TARGET=gke (images pushed to ${IMAGE_REGISTRY}, tag ${IMAGE_TAG})"
  TARGET=gke LANE_KUBECONFIG="${LANE_KUBECONFIG}" IMAGE_REGISTRY="${IMAGE_REGISTRY}" IMAGE_TAG="${IMAGE_TAG}" \
    READY_TIMEOUT="${READY_TIMEOUT:-600s}" \
    CHART_EXTRA_ARGS="--set-string operator.env.vllmStandaloneImage=${VLLM_GPU_IMAGE} --set-string operator.env.sglangStandaloneImage=${SGLANG_GPU_IMAGE} ${KAITO_VALUES[*]+${KAITO_VALUES[*]}} ${SNAPSHOT_VALUES[*]+${SNAPSHOT_VALUES[*]}} ${GPU_VALUES[*]+${GPU_VALUES[*]}}" \
    "${ROOT_DIR}/hack/kind/bootstrap.sh"
  log "full platform lane ready — KUBECONFIG=${LANE_KUBECONFIG}"
  exit 0
fi

log "4/5: cert-manager ${CERT_MANAGER_VERSION}, Argo Workflows ${ARGO_WORKFLOWS_VERSION}, CRDs"
kc apply -f "$(manifest "https://github.com/cert-manager/cert-manager/releases/download/${CERT_MANAGER_VERSION}/cert-manager.yaml")"
kc -n cert-manager wait --for=condition=Available --timeout=300s deployment --all
# Argo Workflows, because a ModelPool waits on a Ready ModelArtifact and the artifact
# reconciler onboards it through an Argo Workflow (the first lane run stopped at
# `no matches for kind "Workflow"`). Same install as hack/kind/bootstrap.sh step 10.
kc create ns argo --dry-run=client -o yaml | kc apply -f - >/dev/null
kc apply --server-side --force-conflicts -n argo -f \
  "$(manifest "https://github.com/argoproj/argo-workflows/releases/download/${ARGO_WORKFLOWS_VERSION}/quick-start-minimal.yaml")" >/dev/null
# quick-start-minimal's bundled MinIO pulls from quay.io, which stopped serving anonymous pulls on
# 2026-09-24, and its httpbin demo is unused: dropped as in hack/kind/bootstrap.sh step 10 (the
# artifact repository is pointed at the chart's MinIO below).
kc -n argo delete deployment minio httpbin --ignore-not-found >/dev/null
kc -n argo delete service minio httpbin --ignore-not-found >/dev/null
kc -n argo wait --for=condition=Available --timeout=300s deployment --all
kc apply --server-side --force-conflicts -f "${CHART_DIR}/crds/" >/dev/null

# KAITO (row 2, M20c): WITH_KAITO=1 installs the ragengine controller so the M20c spec can run
# here — the service image is amd64-only and 3.35 GB, which is why kind never runs it. The chart's
# cloudProviderName stays at its azure default: the controller exits on a name it has no SKU
# handler for and there is no gcp one, and the no-compute RAGEngine shape this operator builds
# never asks it to provision a node (docs/lanes/live-gke-lanes.md, M20).
SUBSTRATE_VALUES=()
if [[ "${WITH_SUBSTRATE:-0}" == "1" ]]; then
  if ! kc get --raw /apis/certificates.k8s.io/v1beta1 2>/dev/null | grep -q podcertificaterequests; then
    echo "${CLUSTER} does not serve PodCertificateRequests; delete it and rerun with WITH_SUBSTRATE=1 so it is created with them" >&2
    exit 1
  fi
  log "4b/5: Agent Substrate ${SUBSTRATE_VERSION} + kagent ${KAGENT_V1_VERSION}"
  adk_image="$(KUBECONFIG="${LANE_KUBECONFIG}" KUBE_CONTEXT="$(kc config current-context)" "${ROOT_DIR}/hack/kind/install-kagent-v1.sh" \
    | tee /dev/stderr | sed -n 's/^KAGENT_ADK_IMAGE=//p' | tail -1)"
  [[ -n "${adk_image}" ]] || { echo "install-kagent-v1.sh printed no KAGENT_ADK_IMAGE" >&2; exit 1; }
  SUBSTRATE_VALUES=(--set-string "kagent.adkImage=${adk_image}")
fi

install_kaito

# Prometheus + KEDA, as hack/kind/bootstrap.sh step 7c installs them, so a GPU pool with
# autoscaling.metric QueueDepth scales here on the engine's own queue (M37b with
# E2E_SERVING_ACCELERATOR=gpu-l4).
log "4c/5: Prometheus (chart ${PROMETHEUS_CHART_VERSION}, server only) + KEDA ${KEDA_VERSION}"
helm repo add prometheus-community https://prometheus-community.github.io/helm-charts >/dev/null 2>&1 || true
helm repo add kedacore https://kedacore.github.io/charts >/dev/null 2>&1 || true
helm repo update prometheus-community kedacore >/dev/null
helm upgrade --install prometheus prometheus-community/prometheus --kubeconfig "${LANE_KUBECONFIG}" \
  --version "${PROMETHEUS_CHART_VERSION}" -n monitoring --create-namespace \
  --set alertmanager.enabled=false --set prometheus-pushgateway.enabled=false \
  --set prometheus-node-exporter.enabled=false --set kube-state-metrics.enabled=false \
  --set server.persistentVolume.enabled=false --set server.global.scrape_interval=15s \
  --wait --timeout 5m
helm upgrade --install keda kedacore/keda --kubeconfig "${LANE_KUBECONFIG}" --version "${KEDA_VERSION}" \
  -n keda --create-namespace --wait --timeout 5m

# The onboarding pipeline's image (every pool's ModelArtifact onboards through it), built from this
# tree and pushed beside the operator's, as hack/kind/bootstrap.sh builds it for kind.
log "4d/5: model-onboard image ${IMAGE_REGISTRY}/model-onboard:${IMAGE_TAG}"
docker buildx build --platform=linux/amd64 --provenance=false --push -t "${IMAGE_REGISTRY}/model-onboard:${IMAGE_TAG}" \
  --build-arg "HUGGINGFACE_HUB_VERSION=${HUGGINGFACE_HUB_VERSION}" --build-arg "BOTO3_VERSION=${BOTO3_VERSION}" \
  --build-arg "REQUESTS_VERSION=${REQUESTS_VERSION}" "${ROOT_DIR}/images/model-onboard" >/dev/null

log "5/5: operator (serving profile: GPU images for both engines)"
helm upgrade --install agentidp "${CHART_DIR}" --kubeconfig "${LANE_KUBECONFIG}" \
  -n "${NS}" --create-namespace -f "${ROOT_DIR}/hack/serving/gke-serving-values.yaml" \
  --set operator.image.repository="${IMAGE_REPO}" --set operator.image.tag="${IMAGE_TAG}" \
  --set operator.env.vllmStandaloneImage="${VLLM_GPU_IMAGE}" \
  --set operator.env.sglangStandaloneImage="${SGLANG_GPU_IMAGE}" \
  --set-string workflowTemplates.onboardImage="${IMAGE_REGISTRY}/model-onboard:${IMAGE_TAG}" \
  --set minio.persistence.enabled=true \
  ${KAITO_VALUES[@]+"${KAITO_VALUES[@]}"} ${SUBSTRATE_VALUES[@]+"${SUBSTRATE_VALUES[@]}"} ${GPU_VALUES[@]+"${GPU_VALUES[@]}"} \
  --wait --timeout 10m
kc -n "${NS}" get deploy

# Argo's artifact repository → the chart's MinIO, exactly as hack/kind/bootstrap.sh does and
# for the reason documented there (quick-start-minimal's default points at a driver that does
# not exist, and the onboarding template's output parameters need a working repository).
kc create secret generic minio-artifact-cred -n agentidp-pipelines \
  --from-literal=accesskey=minioadmin --from-literal=secretkey=minioadmin123 \
  --dry-run=client -o yaml | kc apply -f - >/dev/null
kc patch configmap workflow-controller-configmap -n argo --type merge -p "$(cat <<EOF
{"data":{"instanceID":"agentidp","artifactRepository":"archiveLogs: true\ns3:\n  bucket: models\n  endpoint: minio.${NS}.svc.cluster.local:9000\n  insecure: true\n  accessKeySecret:\n    name: minio-artifact-cred\n    key: accesskey\n  secretKeySecret:\n    name: minio-artifact-cred\n    key: secretkey\n"}}
EOF
)" >/dev/null
kc -n argo rollout restart deployment/workflow-controller
kc -n argo rollout status deployment/workflow-controller --timeout=120s
# M67: WITH_NIM=1 installs NVIDIA's NIM Operator for a nim ServingClass. The NGC Secrets are yours
# to create (docs/guides/serving-classes.md, NIM): this script never handles a key.
if [[ "${WITH_NIM:-0}" == "1" ]]; then
  log "NIM Operator ${NIM_OPERATOR_VERSION} (hack/serving/install-nim-operator.sh)"
  KUBECONFIG="${LANE_KUBECONFIG}" "${ROOT_DIR}/hack/serving/install-nim-operator.sh"
fi
log "serving lane ready — KUBECONFIG=${LANE_KUBECONFIG}"
