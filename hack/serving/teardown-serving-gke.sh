#!/usr/bin/env bash
# Deletes the M8b serving lane cluster (both node pools go with it) and the lane kubeconfig.
# Nothing else in the project is touched.
set -euo pipefail
PROJECT="${PROJECT:?set PROJECT}"
ZONE="${ZONE:-us-central1-a}"
CLUSTER="${CLUSTER:-aidp-m8-l4}"
REGION="${ZONE%-*}"
gcloud container clusters delete "${CLUSTER}" --zone "${ZONE}" --project "${PROJECT}" --quiet
# The lane's own Cloud NAT + router (bootstrap step 0); nothing else in the project uses them.
gcloud compute routers nats delete "${NAT_NAME:-${CLUSTER}-nat}" --router "${NAT_ROUTER:-${CLUSTER}-nat-router}" --region "${REGION}" --project "${PROJECT}" --quiet || true
gcloud compute routers delete "${NAT_ROUTER:-${CLUSTER}-nat-router}" --region "${REGION}" --project "${PROJECT}" --quiet || true
rm -f "${LANE_KUBECONFIG:-${TMPDIR:-/tmp}/agentidp-serving-gke.kubeconfig}"
