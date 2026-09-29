{{/*
Component object names are kept literal (not release-name-prefixed) to match the exact
in-cluster DNS names several Go packages hardcode as defaults (e.g.
pkg/pipelinerunner/argo's DefaultNamespace "agentidp-pipelines", or
internal/controller/modelpool_controller.go's default images) and to preserve 1:1 parity
with the hand-written hack/kind/manifests/*.yaml this chart replaces — this operator is
designed as a one-release-per-cluster singleton, not a multi-instance-per-namespace chart,
so release-name prefixing everything would add risk for no real isolation benefit.
*/}}

{{- define "agent-idp.labels" -}}
app.kubernetes.io/name: agent-idp
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version | replace "+" "_" }}
{{- end }}

{{- define "agent-idp.operator.selectorLabels" -}}
control-plane: controller-manager
app.kubernetes.io/name: agent-idp
{{- end }}

{{/*
agent-idp.memoryEmbeddingParameters renders the MemoryClass parameters the dev/e2e classes
share: embed through LiteLLM with the mockllm-embed model (testDoubles) or the operator's
configured embedding model, keyed by the memory-embedding-key Secret. Rendered under "spec:".
*/}}
{{- define "agent-idp.memoryEmbeddingParameters" -}}
parameters:
  dimension: {{ .Values.memory.embedding.dimension | quote }}
  embeddingEndpoint: {{ .Values.memory.embedding.endpoint | default (printf "http://litellm.%s.svc.cluster.local:4000/v1" .Release.Namespace) | quote }}
  embeddingModel: {{ .Values.memory.embedding.model | quote }}
  embeddingApiKeySecret: memory-embedding-key
{{- end }}

{{/*
agent-idp.apiServerEgress renders the egress allowance a pod behind the chart's default-deny needs
to reach the Kubernetes API server. Args: (dict "ctx" $ "name" <policy name> "app" <pod app label>).
networkPolicy.apiServerEgress.mode "cilium" (default, kind) is a CiliumNetworkPolicy toEntities
kube-apiserver: under Cilium a plain NetworkPolicy ipBlock does not match API-server traffic after
DNAT. Mode "cidr" is a plain NetworkPolicy to networkPolicy.apiServerEgress.cidrs on port 443 — GKE
Dataplane V2 serves no CiliumNetworkPolicy and matches the control-plane endpoint IP this way
(`kubectl get endpointslices -n default -l kubernetes.io/service-name=kubernetes`).
*/}}
{{- define "agent-idp.apiServerEgress" -}}
{{- $np := .ctx.Values.networkPolicy.apiServerEgress | default dict -}}
{{- if eq ($np.mode | default "cilium") "cidr" }}
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: {{ .name }}
  namespace: {{ .ctx.Release.Namespace }}
  labels:
    {{- include "agent-idp.labels" .ctx | nindent 4 }}
spec:
  podSelector:
    matchLabels: {app: {{ .app }}}
  policyTypes: [Egress]
  egress:
  - to:
    {{- range $np.cidrs }}
    - ipBlock: {cidr: {{ . | quote }}}
    {{- end }}
    ports:
    - {protocol: TCP, port: {{ $np.port | default 443 }}}
{{- else }}
apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata:
  name: {{ .name }}
  namespace: {{ .ctx.Release.Namespace }}
  labels:
    {{- include "agent-idp.labels" .ctx | nindent 4 }}
spec:
  endpointSelector:
    matchLabels: {app: {{ .app }}}
  egress:
  - toEntities: [kube-apiserver]
{{- end }}
{{- end }}

{{/*
agent-idp.inboundAuthProviders renders the OpenID Connect issuers (besides the cluster's own)
whose tokens the gateway accepts, as the JSON list GATEWAY_AUTH_PROVIDERS carries: the chart's
Dex (its agentidp-gateway client) when enabled, and agentgateway.inboundAuth.providers.
*/}}
{{- define "agent-idp.inboundAuthProviders" -}}
{{- $auth := .Values.agentgateway.inboundAuth -}}
{{- $providers := list -}}
{{- if and $auth.dex .Values.dex.enabled -}}
{{- $providers = append $providers (dict "issuer" (printf "%s/dex" (trimSuffix "/" .Values.apiServer.externalURL)) "audiences" (list $auth.audience) "jwksURL" (printf "http://dex.%s.svc.cluster.local:5556/dex/keys" .Release.Namespace)) -}}
{{- end -}}
{{- range $auth.providers -}}
{{- $providers = append $providers . -}}
{{- end -}}
{{- toJson $providers -}}
{{- end -}}

{{/*
agent-idp.inboundAuthJWT is "true" when the gateway requires callers' JWTs.
*/}}
{{- define "agent-idp.inboundAuthJWT" -}}
{{- if and .Values.agentgateway.enabled (eq .Values.agentgateway.inboundAuth.mode "jwt") -}}true{{- end -}}
{{- end -}}
