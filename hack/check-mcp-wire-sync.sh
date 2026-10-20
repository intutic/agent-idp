#!/usr/bin/env bash
# The dual-era MCP envelope (mcpwire.go) and its tests are kept byte-identical in cmd/memory-mcp
# and images/mock-mcp — two Go modules that share no code. Fails when the copies differ.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
status=0
for f in mcpwire.go mcpwire_test.go; do
  if ! diff -u "${ROOT_DIR}/cmd/memory-mcp/${f}" "${ROOT_DIR}/images/mock-mcp/${f}"; then
    echo "FAIL: cmd/memory-mcp/${f} and images/mock-mcp/${f} differ; edit one and copy it over the other" >&2
    status=1
  fi
done
[ "${status}" -eq 0 ] && echo "OK: mcpwire.go and mcpwire_test.go are identical in cmd/memory-mcp and images/mock-mcp"
exit "${status}"
