#!/usr/bin/env bash
# Re-vendors the kagent CRDs envtest installs (test/crds/external/kagent-*.yaml) from the two
# kagent chart pins in hack/versions.env:
#
#   KAGENT_VERSION     (0.10.x)       -> v1alpha1/v1alpha2: agents, modelconfigs, remotemcpservers
#   KAGENT_V1_VERSION  (1.0.0-alpha*) -> api.kagent.dev/v1alpha3: agents, agenttemplates, harnesses,
#                                        modelconfigs, modelproviderconfigs, remotemcpservers
#
# The two releases' CRDs are in different groups (kagent.dev and api.kagent.dev), so envtest
# installs both side by side: kagent-<kind>.yaml for 0.10.x, kagent-v1-<kind>.yaml for 1.0.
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
pull "${KAGENT_VERSION}" v0
pull "${KAGENT_V1_VERSION}" v1
V0="${WORK}/v0/kagent-crds/templates"
V1="${WORK}/v1/kagent-crds/templates"

header() { # file pin
  printf '# Vendored from oci://ghcr.io/kagent-dev/kagent/helm/kagent-crds templates/%s\n# Pin: %s (hack/versions.env)\n' "$1" "$2"
}

# kagent 0.10.x (group kagent.dev, v1alpha1/v1alpha2) and kagent 1.0 (group api.kagent.dev since
# 1.0.0-alpha5, v1alpha3) no longer share a CRD name, so each is copied verbatim into its own file.
for k in agents modelconfigs remotemcpservers; do
  { header "kagent.dev_${k}.yaml" "v${KAGENT_VERSION} (KAGENT_VERSION)"; cat "${V0}/kagent.dev_${k}.yaml"; } >"${OUT}/kagent-${k}.yaml"
done
for k in agents agenttemplates harnesses modelconfigs modelproviderconfigs remotemcpservers; do
  { header "api.kagent.dev_${k}.yaml" "v${KAGENT_V1_VERSION} (KAGENT_V1_VERSION)"; cat "${V1}/api.kagent.dev_${k}.yaml"; } >"${OUT}/kagent-v1-${k}.yaml"
done
ls -la "${OUT}"/kagent-*.yaml
