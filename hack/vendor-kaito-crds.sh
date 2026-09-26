#!/usr/bin/env bash
# Re-vendors the KAITO RAGEngine CRD envtest installs (test/crds/external/kaito-ragengines.yaml)
# from the kaito repository at KAITO_VERSION (hack/versions.env). Only RAGEngine is vendored: it
# is the one KAITO kind this operator builds (pkg/memory/kaitorag creates one per MemoryBinding)
# — see test/crds/external/README.md's rule.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck disable=SC1091
source "${ROOT_DIR}/hack/versions.env"
OUT="${ROOT_DIR}/test/crds/external/kaito-ragengines.yaml"
URL="https://raw.githubusercontent.com/kaito-project/kaito/${KAITO_VERSION}/config/crd/bases/kaito.sh_ragengines.yaml"
{
  printf '# Vendored from https://github.com/kaito-project/kaito config/crd/bases/kaito.sh_ragengines.yaml\n'
  printf '# Pin: %s (KAITO_VERSION, hack/versions.env)\n' "${KAITO_VERSION}"
  curl -fsSL "${URL}"
} >"${OUT}"
echo "wrote ${OUT}"
