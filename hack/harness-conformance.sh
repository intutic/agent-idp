#!/usr/bin/env bash
# Run the Agent Runtime Contract checker (cmd/agent-conformance) against a harness image,
# locally, with the test doubles as its world: mockllm as its model (which calls an offered echo
# tool, and logs every request it gets), and mock-mcp and mock-utcp as bound tools that require
# their bearer. The same check M25 runs through the live gateway, minus the cluster, plus the
# checks only a local run can make:
#
#   ARC-11   the harness forwards x-agentidp-session on its model calls (mockllm's request log)
#   ARC-14b  a second turn in the same conversation completes (checked through the gateway too)
#   ARC-10   the harness calls a bound tool when its model asks, and answers with the result,
#            over MCP (2026-07-28, stateless, the only revision mock-mcp speaks) and, in a second
#            run, over UTCP
#   ARC-10b  the model is offered only the tools TOOL_<NAME>_TOOLS allows (mock-mcp also offers
#            "reverse", which the binding leaves out)
#   ARC-13   the A2A v1.0 gRPC interface answers, for a harness that serves one: every run sets
#            ARC_GRPC_PORT (the Go SDK's switch) and publishes it
#   ARC-15   a task cancelled mid-turn ends canceled (mockllm holds the turn: mockllm-slow-60)
#   ARC-16   with ARC_LONG set (a duration, e.g. 11m), a turn the model holds that long completes
#   ARC-18   a turn whose model call is held for approval completes: mockllm answers a streamed call
#            with SSE comments for ARC_HELD (default 45s), as the guardian keeps a held call alive
#            (only in the MCP run: it takes that long)
#   ARC-21   with a workspace volume, a task that finished before a restart is answered after it
#   ARC-21b  and a new turn in the same conversation, after the restart, completes
#   ARC-19   the image's USER is numeric and not root (sandboxes set runAsNonRoot)
#   ARC-22   with ARC_INTUTIC=1, in a third run behind the guardian and Intutic's proxy as a
#            sandbox has them (the guardrail provider intutic-proxy: the guardian, the proxy on its
#            localhost, the guardian's relay to the model), with both mock-mcp tools bound: the
#            reverse tool's call runs, then, with an SOP denying it under the name the harness
#            offered it to the model, does not, while the echo tool still does (a Gemini-API
#            class's calls the guardian translates for the proxy). A class on a vendor's hosted
#            model, whose calls the proxy never sees, skips it.
#   ARC-23   in the same run, for a class declaring capabilities.toolGates, with Intutic's
#            tool-call gates beside the harness (images/intutic-gates): with an SOP holding the
#            reverse tool for approval (review_before), the harness asks the gate and does not run
#            it, while the echo tool still runs.
#   ARC-24   in the same run, for a class naming a coding CLI's Intutic hook gate
#            (capabilities.intuticHooks): the gates install it and the harness links it in; with an
#            SOP holding the CLI's own shell tool (review_before, a prompt carrying
#            mockllm-call-shell makes mockllm call it), the turn completes without running it.
#
# The harness runs under the platform's sandbox posture (pkg/sandbox.BuildSandboxTemplate): every
# capability dropped, no privilege escalation, a workspace at /workspace. The posture only a
# cluster has (gVisor, no service-account token, a NetworkPolicy reaching only the platform) is
# M25's, M25b's and M31b's: every catalog harness passes them on the kind lane. The harness gets
# its HarnessClass's defaults.env, from hack/harness-catalog.yaml.
#
#   hack/harness-conformance.sh ghcr.io/intutic/harness-langgraph:dev [extra docker run args...]
#
# A class that takes no tools (capabilities.toolCalling false: Devin's API offers none) is checked
# once, with none bound and without ARC-10.
# ARC_TOOL_PROTOCOLS lists the tool protocols the image reads (default "mcp utcp"), and
# ARC_A2A_VERSIONS the A2A versions it answers, as its HarnessClass declares them (default both;
# "0.3" checks a legacy image in v0.3 only, which the platform translates v1.0 clients for).
# ARC_KEEP=1 leaves the last run's containers up, to look into a failure. ARC_STRICT=1 fails the
# run on a failed SHOULD of the Intutic run too (ARC-22, ARC-23, ARC-24), as CI does.
# Exits non-zero when the image is not conformant. Needs docker and go.
set -euo pipefail

IMAGE="${1:?image reference}"
shift || true
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
NET="arc-conf-$$"
MOCK="arc-mockllm-$$"
MCP="arc-mock-mcp-$$"
UTCP="arc-mock-utcp-$$"
HARNESS="arc-harness-$$"
BRIDGE="arc-bridge-$$"
INTUTIC="arc-intutic-$$"
INTUTIC_IMAGE="${INTUTIC_IMAGE:-ghcr.io/intutic/intutic-proxy:dev}"
GUARDIAN="arc-guardian-$$"
GUARDIAN_IMAGE="${GUARDIAN_IMAGE:-ghcr.io/intutic/guardian:dev}"
GATES="arc-gates-$$"
GATES_IMAGE="${GATES_IMAGE:-ghcr.io/intutic/intutic-gates:dev}"
PORT="${HARNESS_PORT:-18090}"
MOCK_PORT=$((PORT + 1000))
GRPC_PORT=$((PORT + 2000))
INTUTIC_PORT=$((PORT + 3000))
GATE_PORT=$((PORT + 4000))
MOCKLLM_IMAGE="${MOCKLLM_IMAGE:-ghcr.io/intutic/mockllm:dev}"
MOCK_MCP_IMAGE="${MOCK_MCP_IMAGE:-ghcr.io/intutic/mock-mcp:dev}"
MOCK_UTCP_IMAGE="${MOCK_UTCP_IMAGE:-ghcr.io/intutic/mock-utcp:dev}"
ARC_TOOL_PROTOCOLS="${ARC_TOOL_PROTOCOLS:-mcp utcp}"
ARC_A2A_VERSIONS="${ARC_A2A_VERSIONS:-}"
MCP_TOKEN=conformance-mcp-token
UTCP_TOKEN=conformance-utcp-token

reads() { [[ " ${ARC_TOOL_PROTOCOLS} " == *" $1 "* ]]; }

# The env the image's HarnessClass sets (its defaults.env in hack/harness-catalog.yaml), so the
# harness runs here as it runs in a sandbox: an image the catalog does not list gets none.
name="${IMAGE##*/harness-}"
CLASS_ENV=()
while IFS= read -r kv; do
  [[ -n "$kv" ]] && CLASS_ENV+=(-e "$kv")
done < <(python3 "$ROOT_DIR/hack/gen-harness-catalog.py" class-env "${name%%[:@]*}")
# And the command it starts (its defaults.command), in place of the image's entrypoint, as a
# sandbox runs it: an image the catalog does not list runs its own.
CLASS_CMD=()
while IFS= read -r word; do
  [[ -n "$word" ]] && CLASS_CMD+=("$word")
done < <(python3 "$ROOT_DIR/hack/gen-harness-catalog.py" class-command "${name%%[:@]*}")
ENTRYPOINT=()
[[ ${#CLASS_CMD[@]} -gt 0 ]] && ENTRYPOINT=(--entrypoint "${CLASS_CMD[0]}")
# A class whose image speaks another protocol on 8080 (AgentCore's /invocations) serves the
# contract through its bridge, on its a2aPort, in the harness container's network namespace (as
# the sandbox runs it, one pod); the checker reaches that port.
read -r BRIDGE_IMAGE A2A_PORT < <(python3 "$ROOT_DIR/hack/gen-harness-catalog.py" class-bridge "${name%%[:@]*}"; echo)
A2A_PORT="${A2A_PORT:-8080}"
MODEL_API="$(python3 "$ROOT_DIR/hack/gen-harness-catalog.py" class-model-api "${name%%[:@]*}")"
MODEL_API="${MODEL_API:-openai}"
TOOL_GATES="$(python3 "$ROOT_DIR/hack/gen-harness-catalog.py" class-tool-gates "${name%%[:@]*}")"
TOOL_CALLING="$(python3 "$ROOT_DIR/hack/gen-harness-catalog.py" class-tool-calling "${name%%[:@]*}")"
INTUTIC_HOOKS="$(python3 "$ROOT_DIR/hack/gen-harness-catalog.py" class-intutic-hooks "${name%%[:@]*}")"
SOPS_DIR=""

cleanup() {
  if [[ "${ARC_KEEP:-}" == 1 ]]; then
    echo "ARC_KEEP=1: left running: $HARNESS $MOCK $MCP $INTUTIC $GATES $GUARDIAN (network $NET)" >&2
    return
  fi
  docker rm -f "$BRIDGE" "$HARNESS" "$MOCK" "$MCP" "$UTCP" "$INTUTIC" "$GATES" "$GUARDIAN" >/dev/null 2>&1 || true
  docker volume rm "$GATES" "$GATES-events" >/dev/null 2>&1 || true
  [[ -n "$SOPS_DIR" ]] && rm -f "$SOPS_DIR"/*.md && rmdir "$SOPS_DIR"
  docker volume rm "$HARNESS-ws" >/dev/null 2>&1 || true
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

# ARC-19: sandboxes set runAsNonRoot, which the kubelet verifies only for a numeric, non-zero USER.
docker image inspect "$IMAGE" >/dev/null 2>&1 || docker pull -q "$IMAGE" >/dev/null
user="$(docker image inspect -f '{{.Config.User}}' "$IMAGE")"
case "${user%%:*}" in
  '' | 0 | *[!0-9]*) echo "  FAIL ARC-19 MUST   the image runs as a numeric non-root USER — USER is \"${user}\""; exit 1 ;;
  *) echo "  PASS ARC-19 MUST   the image runs as a numeric non-root USER (${user})" ;;
esac

# check runs the harness bound to the echo tool over protocol, then the checker against it. The
# "intutic" run binds mock-mcp's echo and reverse tools, its model behind the Intutic proxy, and
# checks the contract's basics and ARC-22.
check() {
  local protocol="$1" tool_env=() flags=(-url "http://127.0.0.1:${PORT}/" -timeout 3m -grpc-addr "127.0.0.1:${GRPC_PORT}")
  local model_url="http://${MOCK}:8000/v1" model=mockllm
  local net=(--network "$NET" -p "127.0.0.1:${PORT}:${A2A_PORT}" -p "127.0.0.1:${GRPC_PORT}:9090")
  shift
  case "$protocol" in
    mcp) tool_env=(-e TOOL_ECHO_URL=http://mock-mcp:8080/mcp -e TOOL_ECHO_TOKEN="$MCP_TOKEN" -e TOOL_ECHO_PROTOCOL=mcp -e TOOL_ECHO_TOOLS=echo) ;;
    utcp) tool_env=(-e TOOL_ECHO_URL=http://mock-utcp:8080/utcp -e TOOL_ECHO_TOKEN="$UTCP_TOKEN" -e TOOL_ECHO_PROTOCOL=utcp) ;;
    intutic)
      tool_env=(-e TOOL_ECHO_URL=http://mock-mcp:8080/mcp -e TOOL_ECHO_TOKEN="$MCP_TOKEN" -e TOOL_ECHO_PROTOCOL=mcp -e TOOL_ECHO_TOOLS=echo,reverse)
      [[ "$TOOL_GATES" == true ]] && tool_env+=(-e AGENTIDP_INTUTIC_GATE_URL=http://127.0.0.1:4102/check)
      # A coding CLI's own hook gate, as a sandbox gives it (pkg/sandbox.applyGates): the gates'
      # volume read-only, their events directory writable, the hooks' environment.
      [[ -n "$INTUTIC_HOOKS" ]] && tool_env+=(-v "$GATES:/var/run/intutic:ro" -v "$GATES-events:/var/run/intutic-events"
        -e AGENTIDP_INTUTIC_HOOKS_HOME=/var/run/intutic/home
        -e INTUTIC_SNAPSHOT_RULES=/var/run/intutic/home/.intutic/hooks/policy-snapshot.rules
        -e INTUTIC_APPROVED_BYPASSES=/var/run/intutic/home/.intutic/hooks/approved-bypasses.jsonl)
      # The sandbox pod: the harness in the guardian's network namespace, which publishes its ports.
      model_url="http://127.0.0.1:4000/v1" net=(--network "container:$GUARDIAN")
      ;;
  esac
  docker rm -f "$BRIDGE" "$HARNESS" >/dev/null 2>&1 || true
  docker volume rm "$HARNESS-ws" >/dev/null 2>&1 || true
  # The platform's environment, as a sandbox gives it to the harness container (and its bridge).
  platform_env=(-v "$HARNESS-ws:/workspace" -e AGENTIDP_WORKSPACE=/workspace -e ARC_GRPC_PORT=9090
    -e AGENTIDP_MODEL_BASE_URL="$model_url" -e AGENTIDP_MODEL_NAME="$model"
    -e AGENTIDP_A2A_URL="http://127.0.0.1:${PORT}/" ${tool_env[@]+"${tool_env[@]}"})
  docker run -d --name "$HARNESS" "${net[@]}" \
    --cap-drop ALL --security-opt no-new-privileges "${platform_env[@]}" \
    ${CLASS_ENV[@]+"${CLASS_ENV[@]}"} ${ENTRYPOINT[@]+"${ENTRYPOINT[@]}"} "$@" "$IMAGE" \
    ${CLASS_CMD[@]+"${CLASS_CMD[@]:1}"} >/dev/null
  restart="docker restart $HARNESS"
  if [[ -n "$BRIDGE_IMAGE" ]]; then
    docker run -d --name "$BRIDGE" --network "container:$HARNESS" --cap-drop ALL --security-opt no-new-privileges \
      "${platform_env[@]}" -e ARC_PORT="$A2A_PORT" "$BRIDGE_IMAGE" >/dev/null
    # The bridge shares the harness's network namespace: it starts again after it, to join the new one.
    restart="docker restart $HARNESS && docker restart $BRIDGE"
  fi
  for _ in $(seq 1 60); do
    if curl -sSf -m 2 "http://127.0.0.1:${PORT}/.well-known/agent-card.json" >/dev/null 2>&1; then break; fi
    sleep 1
  done
  if [[ "$protocol" == intutic ]]; then
    # Each probe is a conversation of its own, three a check, which a harness may start a server
    # for (OpenClaw its gateway, close to a minute on a CI runner): the run gets 15 minutes.
    flags+=(-model-log "http://127.0.0.1:${MOCK_PORT}/debug/requests" -tool-echo mock-mcp-echo -timeout 15m)
    [[ -n "$ARC_A2A_VERSIONS" ]] && flags+=(-a2a-versions "$ARC_A2A_VERSIONS")
    # ARC-22: the SOP denies the tool under the name the checker found the harness offering it,
    # or, for a harness that calls it through a tool catalog, refuses the catalog's call tool
    # when its arguments name it (a hook_rule); the proxy, which reads SOPs when it starts, is
    # restarted to read it.
    cat > "$GUARDIAN_DIR/refuse-22.sh" <<SH
if [ -n "\$ARC_REFUSED_ARG" ]; then
  printf -- '---\nhook_rule: {"id": "arc-22", "tools": ["%s"], "argContains": ["%s"], "reason": "ARC-22"}\n---\n# ARC-22\n' "\$ARC_REFUSED_TOOL" "\$ARC_REFUSED_ARG"
else
  printf -- '---\ndeny_tools: %s\n---\n# ARC-22\n' "\$ARC_REFUSED_TOOL"
fi > '$SOPS_DIR/arc-22.md'
printf %s "\$ARC_REFUSED_TOOL" > '$GUARDIAN_DIR/arc-22-tool'
docker restart $INTUTIC >/dev/null && $(intutic_ready_cmd)
SH
    echo "== ${IMAGE} behind the Intutic proxy, with both mock-mcp tools bound"
    intutic_check "${flags[@]}" -refuse-cmd "sh '$GUARDIAN_DIR/refuse-22.sh'" || return 1
    rm -f "$SOPS_DIR/arc-22.md"
    docker restart "$INTUTIC" >/dev/null && sh -c "$(intutic_ready_cmd)"
    # The gates compile deny_tools too: wait until they have dropped it, under the shim's name and
    # under the one the harness offered (a CLI's hook gate sees its platform tools by that name).
    if [[ "$TOOL_GATES" == true ]]; then
      n=reverse sh -c "$(gate_allows_cmd)"
      [[ -f "$GUARDIAN_DIR/arc-22-tool" ]] && n="$(cat "$GUARDIAN_DIR/arc-22-tool")" sh -c "$(gate_allows_cmd)"
    fi
    if [[ "$TOOL_GATES" == true ]]; then
      # ARC-23: the SOP holds the tool at the gate, under the harness shim's name for it, which is
      # mock-mcp's own whatever a CLI calls it (reverse), and the gates compile it within seconds:
      # the check waits until the gate holds the call.
      echo "== ${IMAGE} with Intutic's tool-call gates, both mock-mcp tools bound"
      intutic_check "${flags[@]}" -refused-at-gate -refuse-cmd "n=reverse; printf -- '---\\nreview_before: %s\\n---\\n# ARC-23\\n' \"\$n\" > '$SOPS_DIR/arc-23.md' && $(gate_holds_cmd)" || return 1
    fi
    if [[ -n "$INTUTIC_HOOKS" ]]; then
      # ARC-24: the SOP holds the CLI's own shell tool at the CLI's own hook gate (the snapshot it
      # reads is the gates', compiled within seconds), under the name its model is offered it and
      # under Bash, the name Claude Code and Codex give their shell in a hook's payload (Codex
      # offers exec_command).
      echo "== ${IMAGE} with its own hook gate (Intutic's ${INTUTIC_HOOKS})"
      intutic_check "${flags[@]}" -refused-shell -refuse-cmd "n=\"\$ARC_REFUSED_TOOL\"; printf -- '---\\nreview_before: [%s, Bash]\\n---\\n# ARC-24\\n' \"\$n\" > '$SOPS_DIR/arc-24.md' && $(gate_holds_cmd)" || return 1
    fi
    return 0
  fi
  flags+=(-model-log "http://127.0.0.1:${MOCK_PORT}/debug/requests"
    -slow-prompt "agent-runtime-contract cancel probe mockllm-slow-60" -restart-cmd "$restart")
  # A class that takes no tools (its vendor's API offers none, Devin's) is checked without ARC-10.
  [[ "$protocol" != none ]] && flags+=(-tool-echo "mock-${protocol}-echo")
  # ARC-18 in the MCP run: a model call held as the guardian holds one for approval (mockllm
  # keeps the stream alive with SSE comments every 10 s, then answers).
  [[ "$protocol" == mcp ]] && flags+=(-held "${ARC_HELD:-45s}" -timeout 6m)
  if [[ -n "${ARC_LONG:-}" && "$protocol" == mcp ]]; then
    flags+=(-long "$ARC_LONG" -timeout 30m)
  fi
  [[ -n "$ARC_A2A_VERSIONS" ]] && flags+=(-a2a-versions "$ARC_A2A_VERSIONS")
  [[ "$protocol" == mcp ]] && flags+=(-forbidden-tools reverse)
  if [[ "$protocol" == none ]]; then echo "== ${IMAGE}, which takes no tools"; else echo "== ${IMAGE} with a bound ${protocol} tool"; fi
  if ! (cd "$ROOT_DIR" && go run ./cmd/agent-conformance "${flags[@]}"); then
    echo "--- harness logs: the failed tasks ---" >&2
    # No failed task (a turn that completed with the wrong answer) is no reason to stop here.
    docker logs "$HARNESS" 2>&1 | grep -E -A12 "task [0-9a-f-]+ failed" | tail -80 >&2 || true
    echo "--- harness logs: the last lines ---" >&2
    docker logs "$HARNESS" 2>&1 | tail -40 >&2
    [[ -n "$BRIDGE_IMAGE" ]] && { echo "--- bridge logs ---" >&2; docker logs "$BRIDGE" 2>&1 | tail -20 >&2; }
    # The agent's own log files written in the last half hour (OpenClaw's Gateway writes under /tmp/openclaw).
    echo "--- the agent's log files ---" >&2
    docker exec "$HARNESS" sh -c 'find /tmp /workspace -name "*.log" -type f -mmin -30 2>/dev/null | head -5 |
      while read -r f; do echo "== $f (warnings and errors)"; grep -iE "error|fatal|warn|refus|exit" "$f" | tail -n 30 | cut -c1-600
        echo "== $f (last lines)"; tail -n 15 "$f" | cut -c1-400; done' >&2 || true
    return 1
  fi
}

# intutic_check runs the checker for ARC-22 or ARC-23, the containers' logs on a failure.
intutic_check() {
  local out rc=0
  out="$(cd "$ROOT_DIR" && go run ./cmd/agent-conformance "$@")" || rc=$?
  printf '%s\n' "$out"
  # A SHOULD that fails leaves the run conformant: its logs are shown all the same, and with
  # ARC_STRICT=1 (CI: every built-in image passes every check) it fails the run.
  [[ $rc == 0 && "$out" != *"  FAIL "* ]] && return 0
  [[ $rc == 0 && "${ARC_STRICT:-}" == 1 ]] && rc=1
  docker logs "$HARNESS" 2>&1 | tail -40 >&2
  for c in "$INTUTIC" "$GATES" "$GUARDIAN"; do
    echo "--- $c logs ---" >&2
    docker logs "$c" 2>&1 | grep -v '"level"' | tail -20 >&2
  done
  return "$rc"
}

# intutic_ready_cmd waits until the Intutic proxy answers its health check.
intutic_ready_cmd() {
  echo "for _ in \$(seq 1 30); do curl -sSf -m 2 http://127.0.0.1:${INTUTIC_PORT}/health >/dev/null 2>&1 && exit 0; sleep 1; done; exit 1"
}

# gate_allows_cmd waits until the gates let a call to the tool \$n names through.
gate_allows_cmd() {
  echo "for _ in \$(seq 1 30); do curl -sS -m 2 -X POST http://127.0.0.1:${GATE_PORT}/check -d \"{\\\"tool\\\":\\\"\$n\\\",\\\"input\\\":{}}\" 2>/dev/null | grep -q '\"allowed\":true' && exit 0; sleep 1; done; exit 1"
}

# gate_holds_cmd waits until the gates hold a call to the tool \$n names (they compile edited SOPs
# within seconds).
gate_holds_cmd() {
  echo "for _ in \$(seq 1 30); do curl -sS -m 2 -X POST http://127.0.0.1:${GATE_PORT}/check -d \"{\\\"tool\\\":\\\"\$n\\\",\\\"input\\\":{}}\" 2>/dev/null | grep -q '\"allowed\":false' && exit 0; sleep 1; done; exit 1"
}

if [[ "$TOOL_CALLING" == false ]]; then
  check none "$@"
else
  check mcp "$@"
  if reads utcp; then
    check utcp "$@"
  fi
fi
if [[ "${ARC_INTUTIC:-}" == 1 ]]; then
  if [[ "$MODEL_API" == vendor ]]; then
    echo "  SKIP ARC-22 SHOULD  the harness runs on a vendor's hosted model, whose calls the Intutic proxy never sees"
    echo "  SKIP ARC-23 SHOULD  the harness runs on a vendor's hosted model, which this run cannot answer for"
  else
    set -a; . "$ROOT_DIR/hack/versions.env"; set +a
    docker image inspect "$INTUTIC_IMAGE" >/dev/null 2>&1 ||
      docker build -q --provenance=false -t "$INTUTIC_IMAGE" --build-arg "INTUTIC_VERSION=$INTUTIC_VERSION" \
        --build-arg "INTUTIC_PROXY_SHA256_ARM64=$INTUTIC_PROXY_SHA256_ARM64" --build-arg "INTUTIC_PROXY_SHA256_AMD64=$INTUTIC_PROXY_SHA256_AMD64" \
        "$ROOT_DIR/images/intutic-proxy" >/dev/null
    docker image inspect "$GUARDIAN_IMAGE" >/dev/null 2>&1 ||
      docker build -q --provenance=false -t "$GUARDIAN_IMAGE" -f "$ROOT_DIR/Dockerfile.guardian" "$ROOT_DIR" >/dev/null
    [[ "$TOOL_GATES" == true ]] && { docker image inspect "$GATES_IMAGE" >/dev/null 2>&1 ||
      docker build -q --provenance=false -t "$GATES_IMAGE" "$ROOT_DIR/images/intutic-gates" >/dev/null; }
    SOPS_DIR="$(mktemp -d)" GUARDIAN_DIR="$(mktemp -d)"
    chmod 0755 "$SOPS_DIR" "$GUARDIAN_DIR"
    # The sandbox pod (pkg/sandbox.BuildSandboxTemplate): one network namespace, the guardian's,
    # which publishes the harness's ports. In it the Intutic proxy beside the guardian, with the
    # guardian's relay to the model (the guardian translates a Gemini-API class's calls for the
    # proxy), as the controller renders them, and Intutic's tool-call gates, their control plane
    # the guardian (with no approvals API here, a held call stays held). With the gates on, the
    # proxy leaves review_before: to them.
    printf 'intutic: true\n' > "$GUARDIAN_DIR/guardian.yaml"
    docker rm -f "$BRIDGE" "$HARNESS" >/dev/null 2>&1 || true # the last run's, on the ports the guardian publishes now
    docker run -d --rm --name "$GUARDIAN" --network "$NET" -p "127.0.0.1:${PORT}:${A2A_PORT}" -p "127.0.0.1:${GRPC_PORT}:9090" \
      -p "127.0.0.1:${INTUTIC_PORT}:4100" -p "127.0.0.1:${GATE_PORT}:4102" \
      -v "$GUARDIAN_DIR:/etc/guardian:ro" -e GUARDIAN_UPSTREAM_BASE_URL=http://127.0.0.1:4100 \
      -e GUARDIAN_UPSTREAM_API_KEY=sk-arc-conformance -e GUARDIAN_INTUTIC_RELAY_UPSTREAM_URL="http://${MOCK}:8000" \
      "$GUARDIAN_IMAGE" -config /etc/guardian/guardian.yaml >/dev/null
    docker run -d --rm --name "$INTUTIC" --network "container:$GUARDIAN" -v "$SOPS_DIR:/etc/intutic-sops:ro" \
      -e UPSTREAM_URL=http://127.0.0.1:4101 -e INTUTIC_UPSTREAM_WIRE=passthrough \
      -e INTUTIC_LOCAL_BUDGET_ENFORCE=0 -e INTUTIC_HOLDS_AT_GATES=1 \
      "$INTUTIC_IMAGE" >/dev/null
    sh -c "$(intutic_ready_cmd)"
    if [[ "$TOOL_GATES" == true ]]; then
      docker volume create "$GATES" >/dev/null && docker volume create "$GATES-events" >/dev/null
      docker run -d --name "$GATES" --network "container:$GUARDIAN" -v "$SOPS_DIR:/etc/intutic-sops:ro" \
        -v "$GATES:/var/run/intutic" -v "$GATES-events:/var/run/intutic-events" -e INTUTIC_GATES_EVENTS_DIR=/var/run/intutic-events -e INTUTIC_GATES_HOOKS="$INTUTIC_HOOKS" \
        -e INTUTIC_CONTROL_PLANE_URL=http://127.0.0.1:4000 -e INTUTIC_API_KEY=agentidp-gates \
        -e INTUTIC_GATE_BIND=0.0.0.0 \
        "$GATES_IMAGE" >/dev/null
      # Published on the guardian's interface, so the script reaches it from here.
      for _ in $(seq 1 30); do curl -sSf -m 2 "http://127.0.0.1:${GATE_PORT}/healthz" >/dev/null 2>&1 && break; sleep 1; done
      curl -sSf -m 2 "http://127.0.0.1:${GATE_PORT}/healthz" >/dev/null || { echo "the gates never became ready" >&2; docker logs "$GATES" >&2; exit 1; }
    fi
    check intutic "$@"
  fi
fi
