#!/usr/bin/env bash
# Pre-fetch every Go module and Makefile tool CI needs, retrying on network errors.
#
# proxy.golang.org and sum.golang.org occasionally drop a request with an HTTP/2 stream error
# ("stream error: stream ID N; INTERNAL_ERROR"). CI then fails on a download, not on the code:
# four such runs on 2026-10-20 alone, each passing on rerun. The setup-go cache only helps when
# go.sum is unchanged. This script fetches up front and retries only the network part, so a real
# test or lint failure still fails once.
#
# usage: hack/ci-warm-go-cache.sh [make-tool-target...]   (e.g. controller-gen envtest golangci-lint)
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1

# The nested modules, found as `make test-images` finds them. Those run under GOTOOLCHAIN=auto as
# there: arc-kagent-bridge imports kagent's module, which needs a newer Go than the root's.
nested=()
for f in sdk/go/*/go.mod sdk/go/*/cmd/*/go.mod images/*/go.mod; do nested+=("$(dirname "$f")"); done

fetch() {
  local m
  go mod download || return 1
  for m in "${nested[@]}"; do
    (cd "$m" && GOTOOLCHAIN=auto go mod download) || return 1
  done
  [[ $# -eq 0 ]] || make --no-print-directory "$@" || return 1
}

for attempt in 1 2 3; do
  if fetch "$@"; then
    exit 0
  fi
  echo "ci-warm-go-cache: attempt ${attempt} failed; retrying in $((attempt * 15))s" >&2
  sleep $((attempt * 15))
done
echo "ci-warm-go-cache: giving up after 3 attempts" >&2
exit 1
