#!/usr/bin/env bash
# M61c on a one-GPU lane: recreates GKE node NODE's VM through its managed instance group (a new
# instance on a new boot disk), so the pods on it move to another machine without a second GPU,
# which the project's quota (GPUS_ALL_REGIONS 1) does not allow. M61c runs it as
# E2E_KVCACHE_REPLACE_NODE="hack/serving/replace-gpu-node.sh" with the node's name as its argument.
set -euo pipefail
PROJECT="${PROJECT:?set PROJECT}"
ZONE="${ZONE:-us-central1-a}"
NODE="${1:?usage: replace-gpu-node.sh NODE}"
mig="$(gcloud compute instances describe "${NODE}" --zone "${ZONE}" --project "${PROJECT}" \
  --format='value(metadata.items.created-by)')"
[[ -n "${mig}" ]] || { echo "${NODE} is not in a managed instance group" >&2; exit 1; }
gcloud compute instance-groups managed recreate-instances "${mig##*/}" --instances "${NODE}" \
  --zone "${ZONE}" --project "${PROJECT}" --quiet >/dev/null
echo "recreating ${NODE} in ${mig##*/}"
