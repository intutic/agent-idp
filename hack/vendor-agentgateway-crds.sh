#!/usr/bin/env bash
# Re-vendors the gateway-side CRDs envtest installs (test/crds/external/): agentgateway's
# AgentgatewayBackend and AgentgatewayPolicy, rendered from its agentgateway-crds chart at
# AGENTGATEWAY_VERSION, and the Gateway API Inference Extension's InferencePool from its release
# at GATEWAY_API_INFERENCE_EXTENSION_VERSION (hack/versions.env). Only the kinds the operator
# builds are vendored — see test/crds/external/README.md's rule.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck disable=SC1091
source "${ROOT_DIR}/hack/versions.env"
OUT_DIR="${ROOT_DIR}/test/crds/external"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT

helm template agentgateway-crds oci://cr.agentgateway.dev/charts/agentgateway-crds \
  --version "${AGENTGATEWAY_VERSION}" >"${TMP}/agentgateway-crds.yaml"
python3 - "${TMP}/agentgateway-crds.yaml" "${OUT_DIR}" "${AGENTGATEWAY_VERSION}" <<'PYEOF'
import sys, yaml
src, out_dir, version = sys.argv[1:]
want = {"agentgatewaybackends.agentgateway.dev": "agentgateway-agentgatewaybackends.yaml",
        "agentgatewaypolicies.agentgateway.dev": "agentgateway-agentgatewaypolicies.yaml"}
found = set()
# Each document is written as the chart renders it, never re-serialized, so a bump's diff shows
# only what upstream changed.
for raw in open(src).read().split("\n---\n"):
    doc = yaml.safe_load(raw)
    name = (doc or {}).get("metadata", {}).get("name")
    if name in want:
        body = "\n".join(l for l in raw.splitlines() if not l.startswith("# Source:")).strip("-\n")
        with open(f"{out_dir}/{want[name]}", "w") as f:
            f.write(f"# Rendered from oci://cr.agentgateway.dev/charts/agentgateway-crds\n# Pin: {version} (AGENTGATEWAY_VERSION, hack/versions.env)\n---\n{body}\n")
        found.add(name)
missing = set(want) - found
if missing:
    sys.exit(f"agentgateway-crds {version} has no {sorted(missing)}")
PYEOF

{
  printf '# Vendored from https://github.com/kubernetes-sigs/gateway-api-inference-extension v1-manifests.yaml\n'
  printf '# Pin: %s (GATEWAY_API_INFERENCE_EXTENSION_VERSION, hack/versions.env)\n' "${GATEWAY_API_INFERENCE_EXTENSION_VERSION}"
  curl -fsSL "https://github.com/kubernetes-sigs/gateway-api-inference-extension/releases/download/${GATEWAY_API_INFERENCE_EXTENSION_VERSION}/v1-manifests.yaml"
} >"${OUT_DIR}/gatewayapi-inference-inferencepools.yaml"
echo "wrote ${OUT_DIR}/agentgateway-agentgatewaybackends.yaml, agentgateway-agentgatewaypolicies.yaml, gatewayapi-inference-inferencepools.yaml"
