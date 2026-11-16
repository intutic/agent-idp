#!/usr/bin/env bash
# Gives a namespace's agents a Puter folder (docs/guides/puter.md): puter-mcp, the MCP tool server
# for Puter files, as the Service puter-files in that namespace, holding a Puter access token that
# Puter confines to the folder, and puter-mcp confines its paths to again. An agent there binds it
# with a ToolBinding (toolRef kind Service, name puter-files, secretRef puter-files-mcp), printed at
# the end. Run hack/puter/install.sh first.
#
#   KUBECONFIG=<cluster> hack/puter/agent-files.sh <namespace> [folder]
#
#   folder                    under the Puter user's home (default Agents/<namespace>)
#   PUTER_NAMESPACE=puter     where Puter runs
#   PUTER_USER=admin          whose files: the account the token acts for
#   PUTER_PASSWORD_FILE       that account's password; for admin, by default, the first password
#                             Puter printed in its log (gone once admin changes it)
#   PUTER_TOKEN_FILE          a Puter access token to use as is, minted by the user (no sign-in)
#   PUTER_REMINT=1            mint a new token even if the namespace holds one for this folder
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
TARGET_NS="${1:?usage: agent-files.sh <namespace> [folder]}"
FOLDER="${2:-Agents/${TARGET_NS}}"
NS="${PUTER_NAMESPACE:-puter}"
USER_NAME="${PUTER_USER:-admin}"
IMG_PREFIX="${IMAGE_REGISTRY:-ghcr.io/intutic}"
IMG_TAG="${IMAGE_TAG:-dev}"
ROOT="/${USER_NAME}/${FOLDER#/}"

domain="$(kubectl -n "${NS}" get secret puter-config -o jsonpath='{.data.config\.json}' | base64 -d |
  python3 -c 'import json,sys; print(json.load(sys.stdin)["domain"])')"
kubectl create namespace "${TARGET_NS}" --dry-run=client -o yaml | kubectl apply -f -

# A token is minted once per namespace and folder: again with PUTER_REMINT=1, when the folder
# changed (the token is scoped to the folder it was minted for, recorded on its Secret), or when none
# is there.
minted_for="$(kubectl -n "${TARGET_NS}" get secret puter-files-token -o jsonpath='{.metadata.annotations.puter\.agentidp\.io/root}' 2>/dev/null || true)"
have_token="$(kubectl -n "${TARGET_NS}" get secret puter-files-token -o jsonpath='{.data.token}' 2>/dev/null || true)"
if [[ "${PUTER_REMINT:-0}" == "1" || -z "${have_token}" || "${minted_for}" != "${ROOT}" ]]; then
  if [[ -n "${PUTER_TOKEN_FILE:-}" ]]; then
    token_source=(cat "${PUTER_TOKEN_FILE}")
  else
    if [[ -n "${PUTER_PASSWORD_FILE:-}" ]]; then
      password="$(cat "${PUTER_PASSWORD_FILE}")"
    elif [[ "${USER_NAME}" == "admin" ]]; then
      password="$(kubectl -n "${NS}" logs deploy/puter | sed -n 's/.*password for admin is: \([0-9a-f]*\).*/\1/p' | tail -1)"
    fi
    if [[ -z "${password:-}" ]]; then
      echo "no password for Puter user ${USER_NAME}: set PUTER_PASSWORD_FILE, or PUTER_TOKEN_FILE to a token the user minted" >&2
      exit 1
    fi
    request="$(USER_NAME="${USER_NAME}" PASSWORD="${password}" DOMAIN="${domain}" ROOT="${ROOT}" python3 -c \
      'import json,os; print(json.dumps({"username": os.environ["USER_NAME"], "password": os.environ["PASSWORD"], "domain": os.environ["DOMAIN"], "root": os.environ["ROOT"]}))')"
    token_source=(kubectl -n "${NS}" exec -i deploy/puter -c puter -- node -e "$(cat "${ROOT_DIR}/hack/puter/mint-token.js")")
  fi
  # The token goes from the command's output to a private file and into the Secret, never through
  # a variable or an argument; a failed mint leaves the Secret that is there untouched.
  token_file="$(umask 077 && mktemp)"
  trap 'rm -f "${token_file}"' EXIT
  if ! printf '%s' "${request:-}" | "${token_source[@]}" >"${token_file}" || [[ ! -s "${token_file}" ]]; then
    echo "minting a Puter token for ${ROOT} failed; the namespace keeps the token it had" >&2
    exit 1
  fi
  kubectl -n "${TARGET_NS}" create secret generic puter-files-token --from-file=token="${token_file}" \
    --dry-run=client -o yaml | kubectl annotate --local -f - "puter.agentidp.io/root=${ROOT}" -o yaml | kubectl apply -f -
fi
# The credential agents present to puter-mcp (the ToolBinding's): made once.
if ! kubectl -n "${TARGET_NS}" get secret puter-files-mcp >/dev/null 2>&1; then
  kubectl -n "${TARGET_NS}" create secret generic puter-files-mcp --from-literal=api-key="$(openssl rand -hex 24)"
fi

kubectl apply -f - <<EOF
apiVersion: apps/v1
kind: Deployment
metadata: {name: puter-files, namespace: ${TARGET_NS}}
spec:
  selector: {matchLabels: {app: puter-files}}
  template:
    metadata: {labels: {app: puter-files}}
    spec:
      automountServiceAccountToken: false
      securityContext: {runAsNonRoot: true, seccompProfile: {type: RuntimeDefault}}
      containers:
      - name: puter-mcp
        image: ${IMG_PREFIX}/puter-mcp:${IMG_TAG}
        env:
        - {name: PUTER_API_URL, value: "http://puter.${NS}.svc.cluster.local:4100"}
        - {name: PUTER_API_HOST, value: "api.${domain}"}
        - {name: PUTER_TOKEN_FILE, value: /var/run/puter/token}
        - {name: PUTER_ROOT, value: "${ROOT}"}
        - name: PUTER_MCP_TOKEN
          valueFrom: {secretKeyRef: {name: puter-files-mcp, key: api-key}}
        ports: [{containerPort: 8080}]
        readinessProbe: {httpGet: {path: /healthz, port: 8080}}
        resources: {requests: {cpu: 10m, memory: 16Mi}, limits: {memory: 64Mi}}
        securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: [ALL]}}
        volumeMounts: [{name: token, mountPath: /var/run/puter, readOnly: true}]
      volumes:
      - name: token
        secret: {secretName: puter-files-token}
---
apiVersion: v1
kind: Service
metadata: {name: puter-files, namespace: ${TARGET_NS}}
spec:
  selector: {app: puter-files}
  ports: [{port: 8080, targetPort: 8080}]
EOF
kubectl -n "${TARGET_NS}" rollout restart deployment/puter-files >/dev/null
kubectl -n "${TARGET_NS}" rollout status deployment/puter-files --timeout=180s

cat <<EOF

puter-files serves ${ROOT} to ${TARGET_NS}'s agents. Bind it to an agent:

  apiVersion: platform.agentidp.io/v1beta1
  kind: ToolBinding
  metadata: {name: <agent>-puter-files, namespace: ${TARGET_NS}}
  spec:
    agentRef: <agent>
    toolRef: {kind: Service, name: puter-files}
    credentialSource: secret
    secretRef: puter-files-mcp

and in the ManagedAgent:

  tools:
  - name: puter-files
    kind: Service
    url: http://puter-files:8080/mcp
    toolBindingRef: <agent>-puter-files
EOF
