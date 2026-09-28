#!/usr/bin/env bash
# Build the harness images (images/harness-<type>: the ten catalog types on arc-shim, the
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
    langgraph) echo "LANGGRAPH_VERSION=${LANGGRAPH_VERSION} LANGCHAIN_OPENAI_VERSION=${LANGCHAIN_OPENAI_VERSION}" ;;
    crewai) echo "CREWAI_VERSION=${CREWAI_VERSION}" ;;
    autogen) echo "AUTOGEN_VERSION=${AUTOGEN_VERSION}" ;;
    googleadk) echo "GOOGLE_ADK_VERSION=${GOOGLE_ADK_VERSION} LITELLM_PY_VERSION=${LITELLM_PY_VERSION}" ;;
    msagentframework) echo "AGENT_FRAMEWORK_VERSION=${AGENT_FRAMEWORK_VERSION} AGENT_FRAMEWORK_OPENAI_VERSION=${AGENT_FRAMEWORK_OPENAI_VERSION}" ;;
    aider) echo "AIDER_CHAT_VERSION=${AIDER_CHAT_VERSION}" ;;
    openhands) echo "OPENHANDS_SDK_VERSION=${OPENHANDS_SDK_VERSION}" ;;
    sweagent) echo "SWE_AGENT_REF=${SWE_AGENT_REF}" ;;
    goose) echo "GOOSE_VERSION=${GOOSE_VERSION}" ;;
    *) echo "unknown harness type: $1" >&2; return 1 ;;
  esac
}
# context_for prints a type's build context: images/ (so a Dockerfile can COPY arc-shim), except
# harness-echo, a self-contained Go module built from its own directory.
context_for() {
  case "$1" in
    echo) echo "${ROOT_DIR}/images/harness-echo" ;;
    *) echo "${ROOT_DIR}/images" ;;
  esac
}
# arc_skip_for prints the conformance checks an image is exempt from until it is migrated:
# ARC-10 (calling a bound tool) for every harness that does not call its tools yet, ARC-11
# (forwarding x-agentidp-session on model calls) for the adapters that drop it. This table only
# shrinks: an image leaves it when its harness does the thing, and the table goes when it is
# empty.
arc_skip_for() {
  case "$1" in
    crewai|googleadk|sweagent|goose|aider) echo "ARC-10 ARC-11" ;;
    *) echo "ARC-10" ;;
  esac
}
ALL=(echo chat langgraph crewai autogen googleadk msagentframework claudecode aider openhands sweagent goose)
TYPES=("$@")
if [[ ${#TYPES[@]} -eq 0 ]]; then TYPES=("${ALL[@]}"); fi

port="${HARNESS_PORT_BASE:-18100}"  # HARNESS_PORT_BASE lets parallel invocations keep distinct checker ports
for t in "${TYPES[@]}"; do
  dir="${ROOT_DIR}/images/harness-${t}"
  if [[ ! -f "${dir}/Dockerfile" ]]; then
    echo "skip ${t}: no ${dir}/Dockerfile yet" >&2
    continue
  fi
  args=()
  for kv in $(build_args_for "$t"); do args+=(--build-arg "$kv"); done
  image="ghcr.io/intutic/harness-${t}:${TAG}"
  echo "== building ${image}"
  # ${args[@]+...}: an empty array is an unbound variable to bash 3.2 under set -u.
  docker build --provenance=false -t "${image}" -f "${dir}/Dockerfile" ${args[@]+"${args[@]}"} "$(context_for "$t")"
  if [[ "${CHECK:-0}" == "1" ]]; then
    HARNESS_PORT=$port ARC_SKIP="$(arc_skip_for "$t")" bash "${ROOT_DIR}/hack/harness-conformance.sh" "${image}"
    port=$((port + 1))
  fi
  if [[ $LOAD -eq 1 ]]; then
    kind load docker-image "${image}" --name "${KIND_CLUSTER:-agentidp}"
  fi
done
