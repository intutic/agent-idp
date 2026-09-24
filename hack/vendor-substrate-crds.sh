#!/usr/bin/env bash
# Re-vendors the Agent Substrate CRD envtest installs (test/crds/external/substrate-workerpools.yaml)
# from the substrate-crds chart at SUBSTRATE_VERSION (hack/versions.env). Only WorkerPool is
# vendored: it is the one Substrate kind this operator builds (the Workspace reconciler creates a
# per-namespace pool for kagent 1.0 agents) — see test/crds/external/README.md's rule.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck disable=SC1091
source "${ROOT_DIR}/hack/versions.env"
OUT="${ROOT_DIR}/test/crds/external"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT
helm pull oci://ghcr.io/kagent-dev/substrate/helm/substrate-crds --version "${SUBSTRATE_VERSION}" --untar --untardir "${WORK}" >/dev/null
SRC="$(find "${WORK}" -name 'ate.dev_workerpools.yaml' | head -1)"
[[ -n "${SRC}" ]] || { echo "ate.dev_workerpools.yaml not found in substrate-crds ${SUBSTRATE_VERSION}" >&2; exit 1; }
{
  printf '# Vendored from oci://ghcr.io/kagent-dev/substrate/helm/substrate-crds templates/ate.dev_workerpools.yaml\n'
  printf '# Pin: %s (SUBSTRATE_VERSION, hack/versions.env)\n' "${SUBSTRATE_VERSION}"
  cat "${SRC}"
} >"${OUT}/substrate-workerpools.yaml"
echo "wrote ${OUT}/substrate-workerpools.yaml"
