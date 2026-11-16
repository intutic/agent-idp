#!/usr/bin/env bash
# Puter beside the platform (docs/guides/puter.md): upstream's image at PUTER_IMAGE, never built,
# published or vendored here (AGPL-3.0). Puter's AI runs on the platform's models: Puter is an
# External ManagedAgent with no A2A endpoint (a model client), whose budgeted virtual key a small
# adapter presents to the gateway's model router; to Puter the adapter is an Ollama. Users sign in
# through the chart's Dex when its client Secret exists (bootstrap's WITH_PUTER=1 makes it and
# registers the client); Puter keeps its own accounts, admin first. Agents get Puter files through
# hack/puter/agent-files.sh.
#
#   KUBECONFIG=<cluster> hack/puter/install.sh
#
#   PUTER_NAMESPACE=puter             where Puter, its adapter and its agent run
#   PUTER_DOMAIN=puter.localhost      the host users reach Puter at; api.<domain> is its API
#   PUTER_PROTOCOL=http PUTER_PUBLIC_PORT=8080
#                                     the scheme and port in front of it (8080: the port-forward below)
#   PUTER_MODEL_SPEC='{backend: ExternalAPI, provider: openai, model: mockllm}'
#                                     the agent's spec.model: the one model Puter offers
#   PUTER_COST_CEILING_USD=5          the key's budget
#   PUTER_ALLOW_SIGNUP=0              1 lets Dex users create Puter accounts, and opens Puter's own signup
#   PUTER_STORAGE=5Gi                 the volume Puter keeps its database and files on
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
source "${ROOT_DIR}/hack/versions.env"
NS="${PUTER_NAMESPACE:-puter}"
DOMAIN="${PUTER_DOMAIN:-puter.localhost}"
PROTOCOL="${PUTER_PROTOCOL:-http}"
PUBLIC_PORT="${PUTER_PUBLIC_PORT:-8080}"
MODEL_SPEC="${PUTER_MODEL_SPEC:-}"
[[ -n "${MODEL_SPEC}" ]] || MODEL_SPEC='{backend: ExternalAPI, provider: openai, model: mockllm}'
CEILING="${PUTER_COST_CEILING_USD:-5}"
ALLOW_SIGNUP="${PUTER_ALLOW_SIGNUP:-0}"
STORAGE="${PUTER_STORAGE:-5Gi}"
AGENTIDP_NAMESPACE="${AGENTIDP_NAMESPACE:-agentidp-system}"
IMG_PREFIX="${IMAGE_REGISTRY:-ghcr.io/intutic}"
IMG_TAG="${IMAGE_TAG:-dev}"

kubectl create namespace "${NS}" --dry-run=client -o yaml | kubectl apply -f -

echo "Puter's agent: a client of the platform's models, with a budgeted key"
kubectl apply -f - <<EOF
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: puter, namespace: ${NS}}
spec:
  harness: {type: External, external: {}}
  model: ${MODEL_SPEC}
  guardrails: {costCeilingUSD: "${CEILING}"}
EOF
# Read modelAccess once the controller has seen this spec: on a rerun with another model, the
# status still names the old one until then.
for _ in $(seq 60); do
  access="$(kubectl -n "${NS}" get managedagent puter -o jsonpath='{.metadata.generation} {.status.observedGeneration} {.status.modelAccess.baseURL} {.status.modelAccess.apiKeySecret} {.status.modelAccess.model}')"
  read -r generation observed base_url key_secret model <<<"${access}"
  [[ "${generation}" == "${observed}" && -n "${model:-}" ]] && break
  model=""
  sleep 5
done
if [[ -z "${model:-}" ]]; then
  echo "ManagedAgent ${NS}/puter has no status.modelAccess after 5 minutes:" >&2
  kubectl -n "${NS}" get managedagent puter -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}' >&2
  exit 1
fi

echo "the model adapter: ${model} at ${base_url}"
kubectl apply -f - <<EOF
apiVersion: apps/v1
kind: Deployment
metadata: {name: puter-model-adapter, namespace: ${NS}}
spec:
  selector: {matchLabels: {app: puter-model-adapter}}
  template:
    metadata: {labels: {app: puter-model-adapter}}
    spec:
      automountServiceAccountToken: false
      securityContext: {runAsNonRoot: true, seccompProfile: {type: RuntimeDefault}}
      containers:
      - name: adapter
        image: ${IMG_PREFIX}/puter-model-adapter:${IMG_TAG}
        env:
        - {name: GATEWAY_URL, value: "${base_url}"}
        - {name: MODEL, value: "${model}"}
        - {name: API_KEY_FILE, value: /var/run/model-key/api-key}
        ports: [{containerPort: 11434}]
        readinessProbe: {httpGet: {path: /healthz, port: 11434}}
        resources: {requests: {cpu: 10m, memory: 16Mi}, limits: {memory: 64Mi}}
        securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: [ALL]}}
        volumeMounts: [{name: model-key, mountPath: /var/run/model-key, readOnly: true}]
      volumes:
      - name: model-key
        secret: {secretName: ${key_secret}, items: [{key: api-key, path: api-key}]}
---
apiVersion: v1
kind: Service
metadata: {name: puter-model-adapter, namespace: ${NS}}
spec:
  selector: {app: puter-model-adapter}
  ports: [{port: 11434, targetPort: 11434}]
---
# Puter calls an Ollama with the fixed key "ollama": the platform's key is the adapter's, so only
# Puter may reach it.
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: puter-model-adapter, namespace: ${NS}}
spec:
  podSelector: {matchLabels: {app: puter-model-adapter}}
  policyTypes: [Ingress]
  ingress:
  - from: [{podSelector: {matchLabels: {app: puter}}}]
    ports: [{protocol: TCP, port: 11434}]
EOF
kubectl -n "${NS}" rollout status deployment/puter-model-adapter --timeout=180s

# Puter's two signing secrets, made once: a new one signs every user out.
if ! kubectl -n "${NS}" get secret puter-secrets >/dev/null 2>&1; then
  kubectl -n "${NS}" create secret generic puter-secrets \
    --from-literal=jwt_secret_v2="$(openssl rand -hex 32)" --from-literal=url_signature_secret="$(openssl rand -hex 32)"
fi
secret() { kubectl -n "$1" get secret "$2" -o "jsonpath={.data.$3}" | base64 -d; }

# Sign-in through the chart's Dex, when its client for Puter exists. The browser goes to Dex at
# the platform's address; Puter's server calls Dex's token and userinfo endpoints in the cluster.
oidc_secret=""
if kubectl -n "${AGENTIDP_NAMESPACE}" get secret puter-dex-client >/dev/null 2>&1; then
  oidc_secret="$(secret "${AGENTIDP_NAMESPACE}" puter-dex-client client-secret)"
  external_url="$(helm get values agentidp -n "${AGENTIDP_NAMESPACE}" -a -o json | python3 -c 'import json,sys; print(json.load(sys.stdin)["apiServer"]["externalURL"].rstrip("/"))')"
  echo "sign-in through Dex at ${external_url}/dex"
else
  echo "no Secret ${AGENTIDP_NAMESPACE}/puter-dex-client: Puter keeps its own sign-in only (docs/guides/puter.md, Sign-in)"
fi

config="$(JWT="$(secret "${NS}" puter-secrets jwt_secret_v2)" URLSIG="$(secret "${NS}" puter-secrets url_signature_secret)" \
  DOMAIN="${DOMAIN}" PROTOCOL="${PROTOCOL}" PUBLIC_PORT="${PUBLIC_PORT}" NS="${NS}" ALLOW_SIGNUP="${ALLOW_SIGNUP}" \
  OIDC_SECRET="${oidc_secret}" EXTERNAL_URL="${external_url:-}" AGENTIDP_NAMESPACE="${AGENTIDP_NAMESPACE}" \
  python3 "${ROOT_DIR}/hack/puter/config.py")"
printf '%s' "${config}" | kubectl -n "${NS}" create secret generic puter-config --from-file=config.json=/dev/stdin \
  --dry-run=client -o yaml | kubectl apply -f -
checksum="$(printf '%s' "${config}" | shasum -a 256 | cut -c1-16)"

echo "Puter ${PUTER_VERSION} at ${PROTOCOL}://${DOMAIN}:${PUBLIC_PORT}"
kubectl apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: puter-data, namespace: ${NS}}
spec:
  accessModes: [ReadWriteOnce]
  resources: {requests: {storage: ${STORAGE}}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: puter, namespace: ${NS}}
spec:
  replicas: 1
  strategy: {type: Recreate}
  selector: {matchLabels: {app: puter}}
  template:
    metadata:
      labels: {app: puter}
      annotations: {checksum/config: "${checksum}"}
    spec:
      automountServiceAccountToken: false
      securityContext: {runAsNonRoot: true, runAsUser: 1000, runAsGroup: 1000, fsGroup: 1000, seccompProfile: {type: RuntimeDefault}}
      containers:
      - name: puter
        image: ${PUTER_IMAGE}
        ports: [{name: http, containerPort: 4100}]
        startupProbe: {httpGet: {path: /test, port: http, httpHeaders: [{name: Host, value: "${DOMAIN}"}]}, periodSeconds: 5, failureThreshold: 60}
        readinessProbe: {httpGet: {path: /test, port: http, httpHeaders: [{name: Host, value: "${DOMAIN}"}]}, periodSeconds: 10}
        resources: {requests: {cpu: 200m, memory: 512Mi}, limits: {memory: 2Gi}}
        securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
        volumeMounts:
        - {name: config, mountPath: /etc/puter, readOnly: true}
        - {name: data, mountPath: /var/puter}
      volumes:
      - name: config
        secret: {secretName: puter-config}
      - name: data
        persistentVolumeClaim: {claimName: puter-data}
---
apiVersion: v1
kind: Service
metadata: {name: puter, namespace: ${NS}}
spec:
  selector: {app: puter}
  ports: [{name: http, port: 4100, targetPort: http}]
---
# Puter's own Gateway, not the platform's: the platform's runs every request body through the
# agents' guardrail hook, buffered, which Puter's uploads must not be.
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: {name: puter-gateway, namespace: ${NS}}
spec:
  gatewayClassName: agentgateway
  listeners:
  - {name: http, protocol: HTTP, port: 80}
---
# Puter routes on the Host itself (api., site., app. and every user's subdomain): the route passes
# the domain and all its subdomains through, Host intact.
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: puter, namespace: ${NS}}
spec:
  parentRefs: [{name: puter-gateway}]
  hostnames: ["${DOMAIN}", "*.${DOMAIN}"]
  rules:
  - backendRefs: [{name: puter, port: 4100}]
EOF
kubectl -n "${NS}" rollout status deployment/puter --timeout=600s

cat <<EOF

Puter is up. Reach it with
  kubectl -n ${NS} port-forward svc/puter-gateway ${PUBLIC_PORT}:80
and open ${PROTOCOL}://${DOMAIN}:${PUBLIC_PORT}. The admin's first password is in Puter's log
(kubectl -n ${NS} logs deploy/puter | grep 'password for admin'); change it on first sign-in.
Give a namespace's agents a Puter folder with hack/puter/agent-files.sh <namespace>.
EOF
