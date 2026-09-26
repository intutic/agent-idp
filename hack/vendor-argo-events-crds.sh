#!/usr/bin/env bash
# Re-vendors the Argo Events CRDs envtest installs (test/crds/external/argo-events-*.yaml) from
# the ARGO_EVENTS_VERSION pin in hack/versions.env: EventBus, EventSource, Sensor — the three
# kinds the PipelineBinding controller applies (row 6, M19b). Verbatim copies of the release's
# manifests/base/crds files, with a header naming the pin.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
source "${ROOT_DIR}/hack/versions.env"
OUT="${ROOT_DIR}/test/crds/external"
for k in eventbus eventsources sensors; do
  url="https://raw.githubusercontent.com/argoproj/argo-events/${ARGO_EVENTS_VERSION}/manifests/base/crds/argoproj.io_${k}.yaml"
  { printf '# Vendored from %s\n# Pin: %s (ARGO_EVENTS_VERSION, hack/versions.env)\n' "${url}" "${ARGO_EVENTS_VERSION}"; curl -fsSL "${url}"; } >"${OUT}/argo-events-${k}.yaml"
  echo "vendored ${OUT}/argo-events-${k}.yaml"
done
