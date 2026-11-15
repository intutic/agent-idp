#!/usr/bin/env bash
# Re-vendors Argo Workflows' CRDs for envtest (test/crds/external/argo-*.yaml) at
# ARGO_WORKFLOWS_VERSION: Argo's "full" CRDs (with their schemas), verbatim.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=/dev/null
source "${ROOT_DIR}/hack/versions.env"
base="https://raw.githubusercontent.com/argoproj/argo-workflows/${ARGO_WORKFLOWS_VERSION}/manifests/base/crds/full"
for kind in workflows workflowtemplates clusterworkflowtemplates; do
  curl -fsSL --retry 4 -o "${ROOT_DIR}/test/crds/external/argo-${kind}.yaml" "${base}/argoproj.io_${kind}.yaml"
done
echo "vendored Argo Workflows ${ARGO_WORKFLOWS_VERSION} CRDs"
