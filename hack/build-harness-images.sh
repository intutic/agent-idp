#!/usr/bin/env bash
# Build the harness images (images/harness-<type>: the thirteen catalog types on arc-shim, the
# reference harness-chat, and harness-echo, the Go reference that implements the contract
# without the shim) with the
# framework versions pinned in hack/versions.env, and optionally load them into a kind cluster.
#
#   hack/build-harness-images.sh                 # build every catalog image
#   hack/build-harness-images.sh langgraph crewai # build a subset
#   KIND_CLUSTER=agentidp hack/build-harness-images.sh --load langgraph
#   CHECK=1 hack/build-harness-images.sh langgraph  # also run hack/harness-conformance.sh on each
#
# Images are tagged ghcr.io/intutic/harness-<type>:${TAG:-dev}; the build context is images/ so
# every Dockerfile can COPY arc-shim/arc_shim.py. --provenance=false keeps them loadable into
# kind (see hack/kind/bootstrap.sh's gotcha).
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck disable=SC1091
. "${ROOT_DIR}/hack/versions.env"
TAG="${TAG:-dev}"
LOAD=0
if [[ "${1:-}" == "--load" ]]; then LOAD=1; shift; fi

# build_args_for prints the --build-arg values a type's Dockerfile takes (a case, not an
# associative array: macOS ships bash 3.2, which bootstrap runs under).
build_args_for() {
  case "$1" in
    chat|echo) ;;
    claudecode) echo "CLAUDE_CODE_VERSION=${CLAUDE_CODE_VERSION}" ;;
    codex) echo "CODEX_VERSION=${CODEX_VERSION}" ;;
    acp) echo "QWEN_CODE_VERSION=${QWEN_CODE_VERSION}" ;;
    trueforge) echo "TRUEFORGE_VERSION=${TRUEFORGE_VERSION}" ;;
    langgraph) echo "LANGGRAPH_VERSION=${LANGGRAPH_VERSION} LANGCHAIN_OPENAI_VERSION=${LANGCHAIN_OPENAI_VERSION}" ;;
    crewai) echo "CREWAI_VERSION=${CREWAI_VERSION}" ;;
    autogen) echo "AUTOGEN_VERSION=${AUTOGEN_VERSION}" ;;
    googleadk) echo "GOOGLE_ADK_VERSION=${GOOGLE_ADK_VERSION} LITELLM_PY_VERSION=${LITELLM_PY_VERSION}" ;;
    msagentframework) echo "AGENT_FRAMEWORK_VERSION=${AGENT_FRAMEWORK_VERSION} AGENT_FRAMEWORK_OPENAI_VERSION=${AGENT_FRAMEWORK_OPENAI_VERSION}" ;;
    aider) echo "AIDER_CHAT_VERSION=${AIDER_CHAT_VERSION}" ;;
    openhands) echo "OPENHANDS_SDK_VERSION=${OPENHANDS_SDK_VERSION} LITELLM_PY_VERSION=${LITELLM_PY_VERSION}" ;;
    sweagent) echo "SWE_AGENT_REF=${SWE_AGENT_REF} LITELLM_PY_VERSION=${LITELLM_PY_VERSION}" ;;
    goose) echo "GOOSE_VERSION=${GOOSE_VERSION}" ;;
    *) echo "unknown harness type: $1" >&2; return 1 ;;
  esac
}
# context_for prints a type's build context: images/ (so a Dockerfile can COPY arc-shim), except
# harness-echo, which builds from the repository root to reach the Go SDK (sdk/go/arc).
context_for() {
  case "$1" in
    echo) echo "${ROOT_DIR}" ;;
    *) echo "${ROOT_DIR}/images" ;;
  esac
}
ALL=(echo chat langgraph crewai autogen googleadk msagentframework claudecode aider openhands sweagent goose codex acp trueforge)
TYPES=("$@")
if [[ ${#TYPES[@]} -eq 0 ]]; then TYPES=("${ALL[@]}"); fi

# Every harness image carries arc-kagent-bridge, the kagent 1.0 byo entrypoint, copied from its own
# image: built first, from sdk/go/arc/cmd/arc-kagent-bridge (BRIDGE_IMAGE names one already built).
BRIDGE_IMAGE="${BRIDGE_IMAGE:-ghcr.io/intutic/arc-kagent-bridge:${TAG}}"
if [[ "${BUILD_BRIDGE:-1}" == "1" ]]; then
  echo "== building ${BRIDGE_IMAGE}"
  docker build --provenance=false -t "${BRIDGE_IMAGE}" -f "${ROOT_DIR}/sdk/go/arc/cmd/arc-kagent-bridge/Dockerfile" "${ROOT_DIR}"
fi

port="${HARNESS_PORT_BASE:-18100}"  # HARNESS_PORT_BASE lets parallel invocations keep distinct checker ports
for t in "${TYPES[@]}"; do
  dir="${ROOT_DIR}/images/harness-${t}"
  if [[ ! -f "${dir}/Dockerfile" ]]; then
    echo "skip ${t}: no ${dir}/Dockerfile yet" >&2
    continue
  fi
  args=(--build-arg "BRIDGE_IMAGE=${BRIDGE_IMAGE}")
  for kv in $(build_args_for "$t"); do args+=(--build-arg "$kv"); done
  image="ghcr.io/intutic/harness-${t}:${TAG}"
  echo "== building ${image}"
  docker build --provenance=false -t "${image}" -f "${dir}/Dockerfile" "${args[@]}" "$(context_for "$t")"
  if [[ "${CHECK:-0}" == "1" ]]; then
    HARNESS_PORT=$port bash "${ROOT_DIR}/hack/harness-conformance.sh" "${image}"
    port=$((port + 1))
  fi
  if [[ $LOAD -eq 1 ]]; then
    kind load docker-image "${image}" --name "${KIND_CLUSTER:-agentidp}"
  fi
done
