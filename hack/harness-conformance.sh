#!/usr/bin/env bash
# Run the Agent Runtime Contract checker (cmd/agent-conformance) against a harness image,
# locally, with mockllm as its model: the same check M25 runs through the live gateway, minus
# the cluster. Used by `make harness-conformance` and the CI harness-conformance job.
#
#   hack/harness-conformance.sh ghcr.io/intutic/harness-langgraph:dev [extra docker run args...]
#
# Exits non-zero when the image is not conformant. Needs docker and go.
set -euo pipefail

IMAGE="${1:?image reference}"
shift || true
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
NET="arc-conf-$$"
MOCK="arc-mockllm-$$"
HARNESS="arc-harness-$$"
PORT="${HARNESS_PORT:-18090}"
MOCKLLM_IMAGE="${MOCKLLM_IMAGE:-ghcr.io/intutic/mockllm:dev}"

cleanup() {
  docker rm -f "$HARNESS" "$MOCK" >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
}
trap cleanup EXIT

docker image inspect "$MOCKLLM_IMAGE" >/dev/null 2>&1 || docker build --provenance=false -t "$MOCKLLM_IMAGE" "$ROOT_DIR/images/mockllm" >/dev/null
docker network create "$NET" >/dev/null
docker run -d --rm --name "$MOCK" --network "$NET" "$MOCKLLM_IMAGE" >/dev/null
docker run -d --name "$HARNESS" --network "$NET" -p "127.0.0.1:${PORT}:8080" \
  -e AGENTIDP_MODEL_BASE_URL="http://${MOCK}:8000/v1" \
  -e AGENTIDP_MODEL_NAME=mockllm \
  -e AGENTIDP_A2A_URL="http://127.0.0.1:${PORT}/" \
  -e TOOL_DEMO_URL=http://tools.example.invalid/mcp \
  "$@" "$IMAGE" >/dev/null

for _ in $(seq 1 60); do
  if curl -sSf -m 2 "http://127.0.0.1:${PORT}/.well-known/agent-card.json" >/dev/null 2>&1; then break; fi
  sleep 1
done

if ! (cd "$ROOT_DIR" && go run ./cmd/agent-conformance -url "http://127.0.0.1:${PORT}/" -timeout 3m); then
  echo "--- harness logs ---" >&2
  docker logs "$HARNESS" 2>&1 | tail -40 >&2
  exit 1
fi
