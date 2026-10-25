#!/usr/bin/env bash
# check-no-binaries.sh — fail when a compiled executable is tracked. `go build ./...` inside a
# package-main module drops its binary in the source directory, and twice one was committed
# (images/mock-mcp/mock-mcp, 8MB; sdk/go/arc/cmd/arc-kagent-bridge/arc-kagent-bridge, 64MB).
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
found=$(git ls-files -z | xargs -0 file | grep -E ': .*(ELF|Mach-O)' | cut -d: -f1 || true)
if [[ -n "$found" ]]; then
  echo "tracked binaries (git rm --cached them and add them to .gitignore):"
  echo "$found"
  exit 1
fi
echo "OK: no compiled binaries are tracked"
