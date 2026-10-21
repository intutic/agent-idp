#!/usr/bin/env bash
# Re-vendors agent-sandbox's four CRDs (Sandbox, SandboxClaim, SandboxTemplate, SandboxWarmPool)
# into test/crds/external/ from the sandbox-with-extensions.yaml release asset at
# AGENT_SANDBOX_VERSION (hack/versions.env). Only the CRDs are kept: the release's RBAC,
# Deployment and Services are for a live cluster, which bootstrap installs.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck disable=SC1091
source "${ROOT_DIR}/hack/versions.env"
OUT_DIR="${ROOT_DIR}/test/crds/external"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT

URL="https://github.com/kubernetes-sigs/agent-sandbox/releases/download/${AGENT_SANDBOX_VERSION}/sandbox-with-extensions.yaml"
curl -fsSL -o "${TMP}/release.yaml" "${URL}"
python3 - "${TMP}/release.yaml" "${OUT_DIR}" "${AGENT_SANDBOX_VERSION}" "${URL}" <<'PYEOF'
import sys, yaml
src, out_dir, version, url = sys.argv[1:]
want = {"sandboxes.agents.x-k8s.io": "agent-sandbox-sandboxes.yaml",
        "sandboxclaims.extensions.agents.x-k8s.io": "agent-sandbox-sandboxclaims.yaml",
        "sandboxtemplates.extensions.agents.x-k8s.io": "agent-sandbox-sandboxtemplates.yaml",
        "sandboxwarmpools.extensions.agents.x-k8s.io": "agent-sandbox-sandboxwarmpools.yaml"}
found = set()
# Each CRD is written as the release ships it, never re-serialized, so a bump's diff shows only
# what upstream changed.
for raw in open(src).read().split("\n---\n"):
    doc = yaml.safe_load(raw)
    if not doc or doc.get("kind") != "CustomResourceDefinition":
        continue
    name = doc["metadata"]["name"]
    if name in want:
        with open(f"{out_dir}/{want[name]}", "w") as f:
            f.write(f"# Vendored from {url}\n# Pin: {version} (AGENT_SANDBOX_VERSION, hack/versions.env); CRD only.\n---\n{raw.strip('-').strip()}\n")
        found.add(name)
missing = set(want) - found
if missing:
    sys.exit(f"agent-sandbox {version} has no {sorted(missing)}")
PYEOF
echo "wrote ${OUT_DIR}/agent-sandbox-{sandboxes,sandboxclaims,sandboxtemplates,sandboxwarmpools}.yaml"
