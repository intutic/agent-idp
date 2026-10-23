#!/usr/bin/env bash
# Re-vendors the kagent CRDs envtest installs (test/crds/external/kagent-v1-*.yaml) from the
# KAGENT_V1_VERSION chart pin in hack/versions.env: api.kagent.dev/v1alpha3 agents, agenttemplates,
# harnesses, modelconfigs, modelproviderconfigs, remotemcpservers.
#
# Requires helm and python3 (PyYAML). Run from anywhere; writes into the repo.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
source "${ROOT_DIR}/hack/versions.env"
OUT="${ROOT_DIR}/test/crds/external"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT

pull() { # version dest
  helm pull oci://ghcr.io/kagent-dev/kagent/helm/kagent-crds --version "$1" --untar --untardir "${WORK}/$2" >/dev/null
}
pull "${KAGENT_V1_VERSION}" v1
V1="${WORK}/v1/kagent-crds/templates"

header() { # file pin
  printf '# Vendored from oci://ghcr.io/kagent-dev/kagent/helm/kagent-crds templates/%s\n# Pin: %s (hack/versions.env)\n' "$1" "$2"
}

for k in agents agenttemplates harnesses modelconfigs modelproviderconfigs remotemcpservers; do
  { header "api.kagent.dev_${k}.yaml" "v${KAGENT_V1_VERSION} (KAGENT_V1_VERSION)"; cat "${V1}/api.kagent.dev_${k}.yaml"; } >"${OUT}/kagent-v1-${k}.yaml"
done
ls -la "${OUT}"/kagent-v1-*.yaml
