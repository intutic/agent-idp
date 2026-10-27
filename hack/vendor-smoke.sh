#!/usr/bin/env bash
# The vendor-account smoke run: one agent of a vendor-account class (hack/harness-catalog.yaml,
# tier vendor-account) on the vendor's real service, with your own key, through the agent's
# egress gateway. A class of that tier stays off until this passes once, because only the
# vendor's service can answer it: no test double speaks its protocol.
#
#   VENDOR_KEY_FILE=~/cursor.key MODEL=<model> hack/vendor-smoke.sh cursor
#
# VENDOR_KEY_FILE is a file holding the vendor's API key (it never goes on a command line, and it
# is read into a Secret only). MODEL is a model the vendor serves your account (Cursor: `agent
# models`). The cluster is your current kubectl context; the class's image must be in it and the
# class enabled (dev-values.yaml enables the locally built ones). It sends one message through
# the platform's gateway and checks:
#   - the vendor answered (the reply has text);
#   - the sandbox holds no credential (the key is nowhere in its pod or environment);
#   - the egress gateway metered the vendor's traffic (vendor_requests, on the dev chart's
#     usage store).
# The gateway logs no request content. KEEP=1 leaves the namespace for a look.
set -euo pipefail

class="${1:?usage: VENDOR_KEY_FILE=<file> MODEL=<model> hack/vendor-smoke.sh <class>}"
key_file="${VENDOR_KEY_FILE:?VENDOR_KEY_FILE names a file holding the vendor key}"
model="${MODEL:?MODEL is a model the vendor serves your account}"
[[ -s "${key_file}" ]] || { echo "${key_file} is empty or missing" >&2; exit 1; }
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ns="vendor-smoke-${class}"
agent="smoke"
system="${AGENTIDP_NAMESPACE:-agentidp-system}"
gateway="${GATEWAY_URL:-http://agentidp-gateway.${system}.svc.cluster.local}"
context="$(kubectl config current-context)"
echo "== cluster ${context}, class ${class}, model ${model}"

read -r type vendor < <(python3 - "${ROOT_DIR}/hack/harness-catalog.yaml" "${class}" <<'PYEOF'
import sys, yaml
cat = yaml.safe_load(open(sys.argv[1]))
c = next((c for c in cat["classes"] if c["class"] == sys.argv[2]), None)
if c is None or c.get("tier") != "vendor-account":
    sys.exit(f"{sys.argv[2]} is not a vendor-account class of hack/harness-catalog.yaml")
print(c["type"], (c.get("capabilities") or {}).get("vendorModels", [""])[0])
PYEOF
)
kubectl get harnessclass "${class}" >/dev/null || { echo "the cluster has no ${class} HarnessClass: enable it" >&2; exit 1; }

cleanup() {
  if [[ "${KEEP:-}" != 1 ]]; then
    kubectl delete ns "${ns}" --ignore-not-found --wait=false >/dev/null
  fi
}
trap cleanup EXIT
kubectl create ns "${ns}" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl -n "${ns}" create secret generic vendor-key --from-file=api-key="${key_file}" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl apply -f - >/dev/null <<EOF
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata: {name: default-guardrails, namespace: ${ns}}
spec: {dlp: {pii: false, secrets: true, action: redact}}
---
apiVersion: v1
kind: ServiceAccount
metadata: {name: smoke-caller, namespace: ${ns}}
---
apiVersion: v1
kind: Pod
metadata: {name: smoke-curl, namespace: ${ns}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "3600"]}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: ${agent}, namespace: ${ns}}
spec:
  harness: {type: ${type}}
  sandbox: {enabled: true, ttlSeconds: 1800}
  guardrails: {policyRef: default-guardrails}
  model:
    backend: Vendor
    model: ${model}
    vendor: {name: ${vendor}, credentialSecretRef: {name: vendor-key, key: api-key}}
EOF

echo "== waiting for the agent"
for _ in $(seq 1 72); do
  ready="$(kubectl -n "${ns}" get managedagent "${agent}" -o \
    'jsonpath={.status.conditions[?(@.type=="ModelReady")].status}{.status.conditions[?(@.type=="SandboxReady")].status}{.status.conditions[?(@.type=="GatewayReady")].status}')"
  [[ "${ready}" == TrueTrueTrue ]] && break
  sleep 5
done
[[ "${ready}" == TrueTrueTrue ]] || { kubectl -n "${ns}" get managedagent "${agent}" -o yaml >&2; echo "the agent never became ready" >&2; exit 1; }
kubectl -n "${ns}" wait --for=condition=Ready pod/smoke-curl --timeout=120s >/dev/null

echo "== one message through the gateway"
token="$(kubectl -n "${ns}" create token smoke-caller --audience agentidp-gateway --duration 1h)"
body='{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":{"kind":"message","role":"user","messageId":"smoke-1","parts":[{"kind":"text","text":"Reply with the single word: ready"}]}}}'
reply="$(kubectl -n "${ns}" exec smoke-curl -- curl -sS -m 600 -X POST "${gateway}/a2a/${ns}/${agent}/" \
  -H "Authorization: Bearer ${token}" -H "Content-Type: application/json" -d "${body}")"
text="$(python3 -c 'import json,sys; r=json.loads(sys.argv[1]).get("result") or {}; m=r.get("status",{}).get("message") or r; print("".join(p.get("text","") for p in m.get("parts") or []))' "${reply}" 2>/dev/null || true)"
if [[ -z "${text}" ]]; then
  echo "FAIL: the vendor's answer carried no text: ${reply:0:400}" >&2
  kubectl -n "${ns}" logs "deploy/${agent}-guardian" --tail=40 >&2 || true
  kubectl -n "${ns}" logs "${agent}-sandbox" --all-containers --tail=40 >&2 || true
  exit 1
fi
echo "PASS the vendor answered: ${text:0:200}"

echo "== the sandbox holds no credential"
key="$(tr -d '\r\n' < "${key_file}")"
pod="$(kubectl -n "${ns}" get pod "${agent}-sandbox" -o json)"
env="$(kubectl -n "${ns}" exec "${agent}-sandbox" -c harness -- sh -c 'cat /proc/self/environ | tr "\0" "\n"')"
if [[ "${pod}" == *"${key}"* || "${env}" == *"${key}"* ]]; then
  echo "FAIL: the vendor's key is in the sandbox" >&2
  exit 1
fi
echo "PASS no key in the sandbox's pod or environment"

echo "== the gateway metered the vendor's traffic"
metered="$(kubectl -n "${system}" exec deployment/usage-postgres -- psql -U usage -d usage -t -A -c \
  "SELECT COALESCE(SUM(value), 0) FROM usage_events WHERE agent = 'ma-${ns}-${agent}' AND source = 'egress' AND meter = 'vendor_requests';" 2>/dev/null || echo "")"
if [[ -z "${metered}" ]]; then
  echo "SKIP no usage store to read (not the dev chart)"
elif [[ "${metered}" -gt 0 ]]; then
  echo "PASS ${metered} vendor request(s) metered"
else
  echo "FAIL: no vendor request was metered" >&2
  exit 1
fi
echo "== ${class} passed its smoke run: set harnessClasses.${class}.enabled in your values"
