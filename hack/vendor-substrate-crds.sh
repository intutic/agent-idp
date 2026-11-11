#!/usr/bin/env bash
# Re-vendors the Agent Substrate CRDs envtest installs (test/crds/external/substrate-*.yaml) from
# the substrate-crds chart at SUBSTRATE_VERSION (hack/versions.env). Only the kinds this operator
# touches are vendored (test/crds/external/README.md's rule): WorkerPool, which the Workspace
# reconciler creates per namespace and per Substrate SandboxClass, and SandboxConfig, which the
# SandboxClass reconciler reads to decide whether a class is Ready.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck disable=SC1091
source "${ROOT_DIR}/hack/versions.env"
OUT="${ROOT_DIR}/test/crds/external"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT
helm pull oci://ghcr.io/kagent-dev/substrate/helm/substrate-crds --version "${SUBSTRATE_VERSION}" --untar --untardir "${WORK}" >/dev/null
for plural in workerpools sandboxconfigs; do
  SRC="$(find "${WORK}" -name "ate.dev_${plural}.yaml" | head -1)"
  [[ -n "${SRC}" ]] || { echo "ate.dev_${plural}.yaml not found in substrate-crds ${SUBSTRATE_VERSION}" >&2; exit 1; }
  {
    printf '# Vendored from oci://ghcr.io/kagent-dev/substrate/helm/substrate-crds templates/ate.dev_%s.yaml\n' "${plural}"
    printf '# Pin: %s (SUBSTRATE_VERSION, hack/versions.env)\n' "${SUBSTRATE_VERSION}"
    cat "${SRC}"
  } >"${OUT}/substrate-${plural}.yaml"
  echo "wrote ${OUT}/substrate-${plural}.yaml"
done
