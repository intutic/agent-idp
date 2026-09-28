#!/usr/bin/env bash
# Run the Agent Runtime Contract checker (cmd/agent-conformance) against a harness image,
# locally, with the test doubles as its world: mockllm as its model (which calls an offered echo
# tool, and logs every request it gets), and mock-mcp and mock-utcp as bound tools that require
# their bearer. The same check M25 runs through the live gateway, minus the cluster, plus the
# checks only a local run can make:
#
#   ARC-11   the harness forwards x-agentidp-session on its model calls (mockllm's request log)
#   ARC-10   the harness calls a bound tool when its model asks, and answers with the result,
#            over MCP and, in a second run, over UTCP
#   ARC-10b  the model is offered only the tools TOOL_<NAME>_TOOLS allows (mock-mcp also offers
#            "reverse", which the binding leaves out)
#
#   hack/harness-conformance.sh ghcr.io/intutic/harness-langgraph:dev [extra docker run args...]
#
# ARC_SKIP lists check ids an image is exempt from (space-separated); ARC_TOOL_PROTOCOLS the tool
# protocols it reads (default "mcp utcp"). Exits non-zero when the image is not conformant.
# Needs docker and go.
set -euo pipefail

IMAGE="${1:?image reference}"
shift || true
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
NET="arc-conf-$$"
MOCK="arc-mockllm-$$"
MCP="arc-mock-mcp-$$"
UTCP="arc-mock-utcp-$$"
HARNESS="arc-harness-$$"
PORT="${HARNESS_PORT:-18090}"
MOCK_PORT=$((PORT + 1000))
MOCKLLM_IMAGE="${MOCKLLM_IMAGE:-ghcr.io/intutic/mockllm:dev}"
MOCK_MCP_IMAGE="${MOCK_MCP_IMAGE:-ghcr.io/intutic/mock-mcp:dev}"
MOCK_UTCP_IMAGE="${MOCK_UTCP_IMAGE:-ghcr.io/intutic/mock-utcp:dev}"
ARC_SKIP="${ARC_SKIP:-}"
ARC_TOOL_PROTOCOLS="${ARC_TOOL_PROTOCOLS:-mcp utcp}"
MCP_TOKEN=conformance-mcp-token
UTCP_TOKEN=conformance-utcp-token

skipped() { [[ " ${ARC_SKIP} " == *" $1 "* ]]; }
reads() { [[ " ${ARC_TOOL_PROTOCOLS} " == *" $1 "* ]]; }

cleanup() {
  docker rm -f "$HARNESS" "$MOCK" "$MCP" "$UTCP" >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
}
trap cleanup EXIT

# A missing test double is built from its source; CI starts from none, so it always tests the
# doubles at this commit. Locally, rebuild them after changing one (their images are :dev).
for pair in "$MOCKLLM_IMAGE:mockllm" "$MOCK_MCP_IMAGE:mock-mcp" "$MOCK_UTCP_IMAGE:mock-utcp"; do
  image="${pair%:*}" dir="${pair##*:}"
  docker image inspect "$image" >/dev/null 2>&1 || docker build --provenance=false -t "$image" "$ROOT_DIR/images/$dir" >/dev/null
done
docker network create "$NET" >/dev/null
docker run -d --rm --name "$MOCK" --network "$NET" -p "127.0.0.1:${MOCK_PORT}:8000" "$MOCKLLM_IMAGE" >/dev/null
docker run -d --rm --name "$MCP" --network "$NET" --network-alias mock-mcp -e MOCK_MCP_TOKEN="$MCP_TOKEN" "$MOCK_MCP_IMAGE" >/dev/null
docker run -d --rm --name "$UTCP" --network "$NET" --network-alias mock-utcp -e MOCK_UTCP_TOKEN="$UTCP_TOKEN" \
  -e MOCK_UTCP_BASE_URL=http://mock-utcp:8080 "$MOCK_UTCP_IMAGE" >/dev/null

# check runs the harness bound to the echo tool over protocol, then the checker against it.
check() {
  local protocol="$1" tool_env=() flags=(-url "http://127.0.0.1:${PORT}/" -timeout 3m)
  shift
  case "$protocol" in
    mcp) tool_env=(-e TOOL_ECHO_URL=http://mock-mcp:8080/mcp -e TOOL_ECHO_TOKEN="$MCP_TOKEN" -e TOOL_ECHO_PROTOCOL=mcp -e TOOL_ECHO_TOOLS=echo) ;;
    utcp) tool_env=(-e TOOL_ECHO_URL=http://mock-utcp:8080/utcp -e TOOL_ECHO_TOKEN="$UTCP_TOKEN" -e TOOL_ECHO_PROTOCOL=utcp) ;;
  esac
  docker rm -f "$HARNESS" >/dev/null 2>&1 || true
  docker run -d --name "$HARNESS" --network "$NET" -p "127.0.0.1:${PORT}:8080" \
    -e AGENTIDP_MODEL_BASE_URL="http://${MOCK}:8000/v1" \
    -e AGENTIDP_MODEL_NAME=mockllm \
    -e AGENTIDP_A2A_URL="http://127.0.0.1:${PORT}/" \
    "${tool_env[@]}" "$@" "$IMAGE" >/dev/null
  for _ in $(seq 1 60); do
    if curl -sSf -m 2 "http://127.0.0.1:${PORT}/.well-known/agent-card.json" >/dev/null 2>&1; then break; fi
    sleep 1
  done
  skipped ARC-11 || flags+=(-model-log "http://127.0.0.1:${MOCK_PORT}/debug/requests")
  if ! skipped ARC-10; then
    flags+=(-tool-echo "mock-${protocol}-echo")
    [[ "$protocol" == mcp ]] && flags+=(-forbidden-tools reverse)
  fi
  echo "== ${IMAGE} with a bound ${protocol} tool"
  if ! (cd "$ROOT_DIR" && go run ./cmd/agent-conformance "${flags[@]}"); then
    echo "--- harness logs ---" >&2
    docker logs "$HARNESS" 2>&1 | tail -40 >&2
    return 1
  fi
}

[[ -n "$ARC_SKIP" ]] && echo "== exempt, until the image is migrated: ${ARC_SKIP}"
check mcp "$@"
if reads utcp && ! skipped ARC-10; then
  check utcp "$@"
fi
