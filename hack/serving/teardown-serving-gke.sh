#!/usr/bin/env bash
# Deletes the M8b serving lane cluster (both node pools go with it) and the lane kubeconfig.
# Nothing else in the project is touched.
set -euo pipefail
PROJECT="${PROJECT:?set PROJECT}"
ZONE="${ZONE:-us-central1-a}"
CLUSTER="${CLUSTER:-aidp-m8-l4}"
gcloud container clusters delete "${CLUSTER}" --zone "${ZONE}" --project "${PROJECT}" --quiet
rm -f "${LANE_KUBECONFIG:-${TMPDIR:-/tmp}/agentidp-serving-gke.kubeconfig}"
