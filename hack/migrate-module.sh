#!/usr/bin/env bash
# M25: rename the Go module (and optionally the image prefix) — see docs/migration/module-rename.md.
#
#   hack/migrate-module.sh --module github.com/<org>/agent-idp [--image-prefix ghcr.io/<org>] [--apply | --keep]
#
# Default is a DRY RUN: the repository is copied to a temporary directory, rewritten there, and
# verified (go build + go vet across every module, controller-gen output unchanged, the unit and
# envtest suites, and a chart render) — the working tree is never touched. --apply rewrites the
# working tree in place instead and runs the same verification; review the result with `git diff`.
# The dry-run copy is deleted on exit unless --keep is given (to inspect what would change).
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OLD_MODULE="$(cd "${ROOT_DIR}" && go list -m)"
NEW_MODULE=""
IMAGE_PREFIX=""
APPLY=false
KEEP=false

while [[ $# -gt 0 ]]; do
  case "$1" in
    --module) NEW_MODULE="$2"; shift 2 ;;
    --image-prefix) IMAGE_PREFIX="$2"; shift 2 ;;
    --apply) APPLY=true; shift ;;
    --keep) KEEP=true; shift ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done
[[ -n "${NEW_MODULE}" ]] || { echo "--module is required" >&2; exit 2; }
[[ "${NEW_MODULE}" != "${OLD_MODULE}" ]] || { echo "module is already ${NEW_MODULE}" >&2; exit 2; }

log() { printf '\n==> %s\n' "$*"; }

if ${APPLY}; then
  WORK="${ROOT_DIR}"
  log "APPLYING in the working tree: ${OLD_MODULE} -> ${NEW_MODULE}"
else
  WORK="$(mktemp -d "${TMPDIR:-/tmp}/agentidp-migrate.XXXXXX")"
  ${KEEP} || trap 'rm -rf "${WORK}"' EXIT
  log "dry run in ${WORK} (working tree untouched): ${OLD_MODULE} -> ${NEW_MODULE}"
  rsync -a --exclude .git --exclude bin --exclude cover.out "${ROOT_DIR}/" "${WORK}/"
  # Tool binaries are reused, not rebuilt.
  ln -s "${ROOT_DIR}/bin" "${WORK}/bin"
fi
cd "${WORK}"

# Text files only, never .git or tool binaries.
files_containing() { grep -rlI --exclude-dir=.git --exclude-dir=bin -- "$1" . || true; }

log "1/3: module path in Go sources, go.mod files, PROJECT, chart metadata and docs"
count=0
while IFS= read -r f; do
  [[ -z "${f}" ]] && continue
  OLD="${OLD_MODULE}" NEW="${NEW_MODULE}" perl -pi -e 's#\Q$ENV{OLD}\E#$ENV{NEW}#g' "${f}"
  count=$((count + 1))
done < <(files_containing "${OLD_MODULE}")
echo "rewrote ${count} files"

if [[ -n "${IMAGE_PREFIX}" ]]; then
  log "2/3: image prefix agentidp/ -> ${IMAGE_PREFIX}/"
  # Only image references: "agentidp/<name>" at a token start (after space, quote, colon, =,
  # or line start). Never touches platform.agentidp.io/... API groups or labels, and runs after
  # the module rewrite so a new module path containing "agentidp/" isn't mistaken for an image.
  count=0
  while IFS= read -r f; do
    [[ -z "${f}" ]] && continue
    PREFIX="${IMAGE_PREFIX}" perl -pi -e 's#(^|[\s"\x27:=])agentidp/(?=[a-z])#$1$ENV{PREFIX}/#g' "${f}"
    count=$((count + 1))
  done < <(grep -rlIE --exclude-dir=.git --exclude-dir=bin --exclude-dir=docs '(^|[[:space:]"'"'"':=])agentidp/[a-z]' \
             charts hack test images config Makefile Dockerfile* cmd internal pkg 2>/dev/null || true)
  echo "rewrote ${count} files"
else
  log "2/3: image prefix unchanged (no --image-prefix)"
fi

log "3/3: verify"
gofmt -l . | grep -v '^bin/' && { echo "gofmt reports unformatted files" >&2; exit 1; } || true
go build ./... && go vet ./...
for mod in images/*/go.mod; do
  (cd "$(dirname "${mod}")" && go build ./... && go vet ./...)
done
# Generated output must not depend on the module path in any way the rewrite missed.
cp -r config/crd/bases "${TMPDIR:-/tmp}/crd-before.$$"
make manifests generate >/dev/null
diff -r "${TMPDIR:-/tmp}/crd-before.$$" config/crd/bases >/dev/null || { echo "controller-gen output changed after rewrite" >&2; exit 1; }
rm -rf "${TMPDIR:-/tmp}/crd-before.$$"
KUBEBUILDER_ASSETS="$(bin/setup-envtest use "$(sed -n 's/^ENVTEST_K8S_VERSION=//p' hack/versions.env)" --bin-dir "${ROOT_DIR}/bin" -p path)" \
  go test $(go list ./... | grep -v /e2e) >/dev/null
helm template agentidp charts/agent-idp -f charts/agent-idp/dev-values.yaml >/dev/null
left="$(grep -rlI --exclude-dir=.git --exclude-dir=bin -- "${OLD_MODULE}" . || true)"
[[ -z "${left}" ]] || { echo "old module path still present in: ${left}" >&2; exit 1; }

log "verified: builds, vets, generates identically, unit+envtest suites pass, chart renders"
${APPLY} || log "dry run only; rerun with --apply to rewrite the working tree (then rebuild images and run the e2e suite)"
