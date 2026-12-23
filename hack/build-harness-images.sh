#!/usr/bin/env bash
# Build the harness images the catalog lists (hack/harness-catalog.yaml: the catalog classes' images
# on arc-shim, the reference harness-chat, harness-echo, the Go reference that implements the
# contract without the shim, and the family base images they build FROM) with the versions pinned
# in hack/versions.env, and optionally load them into a kind cluster.
#
#   hack/build-harness-images.sh                 # build every catalog image
#   hack/build-harness-images.sh langgraph crewai # build a subset (each with the base it is FROM)
#   KIND_CLUSTER=agentidp hack/build-harness-images.sh --load langgraph
#   CHECK=1 hack/build-harness-images.sh langgraph  # also run hack/harness-conformance.sh on each
#
# Images are tagged ghcr.io/intutic/harness-<name>:${TAG:-dev}; the build context is images/ so
# every Dockerfile can COPY arc-shim/arc_shim.py. --provenance=false keeps them loadable into
# kind (see hack/kind/bootstrap.sh's gotcha).
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck disable=SC1091
. "${ROOT_DIR}/hack/versions.env"
TAG="${TAG:-dev}"
LOAD=0
if [[ "${1:-}" == "--load" ]]; then LOAD=1; shift; fi

CATALOG=(python3 "${ROOT_DIR}/hack/gen-harness-catalog.py")
if [[ $# -eq 0 ]]; then
  read -r -a TYPES <<<"$("${CATALOG[@]}" images)"
else
  read -r -a TYPES <<<"$("${CATALOG[@]}" with-bases "$@")"
fi

# Every harness image carries arc-kagent-bridge, the kagent 1.0 byo entrypoint, copied from its own
# image: built first, from sdk/go/arc/cmd/arc-kagent-bridge (BRIDGE_IMAGE names one already built).
BRIDGE_IMAGE="${BRIDGE_IMAGE:-ghcr.io/intutic/arc-kagent-bridge:${TAG}}"
if [[ "${BUILD_BRIDGE:-1}" == "1" ]]; then
  echo "== building ${BRIDGE_IMAGE}"
  docker build --provenance=false -t "${BRIDGE_IMAGE}" -f "${ROOT_DIR}/sdk/go/arc/cmd/arc-kagent-bridge/Dockerfile" "${ROOT_DIR}"
fi

# Agents run on workers only (a control plane that has any is tainted), so only workers get the
# images: the nightly ones are tens of gigabytes a node. A single-node cluster has just the one.
workers=""
if [[ $LOAD -eq 1 ]]; then
  workers="$(kind get nodes --name "${KIND_CLUSTER:-agentidp}" | { grep -v 'control-plane' || true; } | paste -sd, -)"
fi

port="${HARNESS_PORT_BASE:-18100}"  # HARNESS_PORT_BASE lets parallel invocations keep distinct checker ports
for t in "${TYPES[@]}"; do
  dir="${ROOT_DIR}/images/harness-${t}"
  if [[ ! -f "${dir}/Dockerfile" ]]; then
    echo "skip ${t}: no ${dir}/Dockerfile yet" >&2
    continue
  fi
  args=(--build-arg "BRIDGE_IMAGE=${BRIDGE_IMAGE}")
  for kv in $("${CATALOG[@]}" build-args "$t") $(TAG="$TAG" "${CATALOG[@]}" base-args); do args+=(--build-arg "$kv"); done
  context="${ROOT_DIR}/images"
  [[ "$("${CATALOG[@]}" context "$t")" == root ]] && context="${ROOT_DIR}"
  image="ghcr.io/intutic/harness-${t}:${TAG}"
  echo "== building ${image}"
  docker build --provenance=false -t "${image}" -f "${dir}/Dockerfile" "${args[@]}" "$context"
  if [[ "${CHECK:-0}" == "1" ]] && "${CATALOG[@]}" checked "$t"; then
    HARNESS_PORT=$port bash "${ROOT_DIR}/hack/harness-conformance.sh" "${image}"
    port=$((port + 1))
  fi
  if [[ $LOAD -eq 1 ]]; then
    kind load docker-image "${image}" --name "${KIND_CLUSTER:-agentidp}" ${workers:+--nodes "${workers}"}
  fi
done
