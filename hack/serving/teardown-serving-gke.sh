#!/usr/bin/env bash
# Deletes the M8b serving lane cluster (both node pools go with it) and the lane kubeconfig.
# Nothing else in the project is touched.
set -euo pipefail
PROJECT="${PROJECT:?set PROJECT}"
ZONE="${ZONE:-us-central1-a}"
CLUSTER="${CLUSTER:-aidp-m8-l4}"
REGION="${ZONE%-*}"
LANE_KUBECONFIG="${LANE_KUBECONFIG:-${TMPDIR:-/tmp}/agentidp-serving-gke.kubeconfig}"
# Deleting a cluster does not delete the disks its PVCs provisioned (found live on the closing
# lane, 2026-09-26: five orphaned pd-standard disks). Release them through the cluster first, then
# sweep any still labelled with this cluster's name and attached to nothing.
if [[ -f "${LANE_KUBECONFIG}" ]] && kubectl --kubeconfig "${LANE_KUBECONFIG}" get nodes >/dev/null 2>&1; then
  kubectl --kubeconfig "${LANE_KUBECONFIG}" delete pvc --all -A --wait=true --timeout=300s || true
fi
gcloud container clusters delete "${CLUSTER}" --zone "${ZONE}" --project "${PROJECT}" --quiet
gcloud compute disks list --project "${PROJECT}" --filter="labels.goog-k8s-cluster-name=${CLUSTER} AND -users:*" \
  --format='value(name,zone.basename())' | while read -r disk zone; do
  [[ -n "${disk}" ]] && gcloud compute disks delete "${disk}" --zone "${zone}" --project "${PROJECT}" --quiet
done
# WITH_POD_SNAPSHOTS' bucket (bootstrap step 2b), with every memory image and every IAM grant
# the lane made (they were granted on the bucket, never the project).
SNAPSHOT_BUCKET="${SNAPSHOT_BUCKET:-${PROJECT}-${CLUSTER}-snapshots}"
if gcloud storage buckets describe "gs://${SNAPSHOT_BUCKET}" --project "${PROJECT}" >/dev/null 2>&1; then
  gcloud storage rm --recursive "gs://${SNAPSHOT_BUCKET}" --project "${PROJECT}" --quiet
fi
# The lane's own Cloud NAT + router (bootstrap step 0); nothing else in the project uses them.
gcloud compute routers nats delete "${NAT_NAME:-${CLUSTER}-nat}" --router "${NAT_ROUTER:-${CLUSTER}-nat-router}" --region "${REGION}" --project "${PROJECT}" --quiet || true
gcloud compute routers delete "${NAT_ROUTER:-${CLUSTER}-nat-router}" --region "${REGION}" --project "${PROJECT}" --quiet || true
rm -f "${LANE_KUBECONFIG}"
