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

{{/*
The object store (values objectStore): its S3 endpoint ("" = AWS S3), the name of its
credentials Secret (objectStore.credentialsSecret, else agentidp-object-store, which the chart
writes for its development MinIO), and whether one is configured at all. With minio.enabled and
neither endpoint nor Secret set, the store is the chart's MinIO.
*/}}
{{- define "agent-idp.objectStore.endpoint" -}}
{{- if .Values.objectStore.endpoint -}}
{{ .Values.objectStore.endpoint }}
{{- else if and .Values.minio.enabled (not .Values.objectStore.credentialsSecret) -}}
http://minio.{{ .Release.Namespace }}.svc.cluster.local:9000
{{- end -}}
{{- end }}

{{- define "agent-idp.objectStore.secret" -}}
{{ .Values.objectStore.credentialsSecret | default "agentidp-object-store" }}
{{- end }}

{{- define "agent-idp.objectStore.provider" -}}
{{- $endpoint := include "agent-idp.objectStore.endpoint" . -}}
{{- if .Values.objectStore.provider -}}
{{ .Values.objectStore.provider }}
{{- else if not $endpoint -}}
AWS
{{- else if contains "storage.googleapis.com" $endpoint -}}
GCS
{{- else if and .Values.minio.enabled (not .Values.objectStore.endpoint) -}}
Minio
{{- else -}}
Other
{{- end -}}
{{- end }}

{{- define "agent-idp.objectStore.configured" -}}
{{- if or .Values.objectStore.credentialsSecret .Values.minio.enabled -}}true{{- end -}}
{{- end }}

{{/*
The AWS_* environment a pipeline step reaches the object store with, from its credentials Secret
in the pipelines namespace.
*/}}
{{- define "agent-idp.objectStore.awsEnv" -}}
{{- $secret := include "agent-idp.objectStore.secret" . -}}
- name: AWS_ACCESS_KEY_ID
  valueFrom: {secretKeyRef: {name: {{ $secret | quote }}, key: accessKeyId}}
- name: AWS_SECRET_ACCESS_KEY
  valueFrom: {secretKeyRef: {name: {{ $secret | quote }}, key: secretAccessKey}}
{{- with include "agent-idp.objectStore.endpoint" . }}
- {name: AWS_ENDPOINT_URL, value: {{ . | quote }}}
{{- end }}
- {name: AWS_DEFAULT_REGION, value: {{ .Values.objectStore.region | quote }}}
{{- /* boto3 1.36+ sends a checksum trailer by default, which S3-compatible stores such as GCS
reject (SignatureDoesNotMatch): checksum only where an operation requires it, as before. */}}
- {name: AWS_REQUEST_CHECKSUM_CALCULATION, value: when_required}
- {name: AWS_RESPONSE_CHECKSUM_VALIDATION, value: when_required}
{{- end }}

{{/*
The RCLONE_CONFIG_STORE_* environment that makes remote "store" the object store, for rclone.
*/}}
{{- define "agent-idp.objectStore.rcloneEnv" -}}
{{- $secret := include "agent-idp.objectStore.secret" . -}}
- {name: HOME, value: /tmp}
- {name: RCLONE_CONFIG_STORE_TYPE, value: s3}
- name: RCLONE_CONFIG_STORE_ACCESS_KEY_ID
  valueFrom: {secretKeyRef: {name: {{ $secret | quote }}, key: accessKeyId}}
- name: RCLONE_CONFIG_STORE_SECRET_ACCESS_KEY
  valueFrom: {secretKeyRef: {name: {{ $secret | quote }}, key: secretAccessKey}}
- {name: RCLONE_CONFIG_STORE_REGION, value: {{ .Values.objectStore.region | quote }}}
- {name: RCLONE_CONFIG_STORE_PROVIDER, value: {{ include "agent-idp.objectStore.provider" . | quote }}}
{{- /* The bucket exists (yours, or the dev MinIO's bucket job): never try to create it, which
also needs a permission a bucket-scoped credential lacks. */}}
- {name: RCLONE_CONFIG_STORE_NO_CHECK_BUCKET, value: "true"}
{{- with include "agent-idp.objectStore.endpoint" . }}
- {name: RCLONE_CONFIG_STORE_ENDPOINT, value: {{ . | quote }}}
- {name: RCLONE_CONFIG_STORE_FORCE_PATH_STYLE, value: "true"}
{{- end }}
{{- end }}

{{/*
agent-idp.kyvernoAction maps kyverno.validationFailureAction (Audit, Enforce) to a Kyverno
ValidatingPolicy's validationActions value (Audit, Deny).
*/}}
{{- define "agent-idp.kyvernoAction" -}}
{{- if eq .Values.kyverno.validationFailureAction "Enforce" }}Deny{{ else }}Audit{{ end }}
{{- end }}

{{/*
The ports a sandboxed harness serves the Agent Runtime Contract on, as NetworkPolicy port
entries: 8080 (pkg/harness.Port), each enabled harnessClasses entry's a2aPort (a class whose image
keeps 8080 for another protocol, its bridge on that port), and agentgateway.extraHarnessA2APorts
for classes an installation adds itself.
*/}}
{{- define "agent-idp.harnessA2APorts" -}}
{{- $ports := list 8080 -}}
{{- range $name, $class := .Values.harnessClasses -}}
{{- if and $class.a2aPort (or (not (hasKey $class "enabled")) $class.enabled) -}}
{{- $ports = append $ports (int $class.a2aPort) -}}
{{- end -}}
{{- end -}}
{{- range .Values.agentgateway.extraHarnessA2APorts -}}
{{- $ports = append $ports (int .) -}}
{{- end -}}
{{- range $i, $p := $ports | uniq | sortAlpha }}
{{- if $i }}{{ "\n" }}{{ end }}- {protocol: TCP, port: {{ $p }}}
{{- end -}}
{{- end -}}

{{/*
agent-idp.openshift is "true" on a cluster serving OpenShift's SecurityContextConstraints, whose
restricted SCC assigns pods' user and fsGroup from the namespace's range and refuses fixed ones.
*/}}
{{- define "agent-idp.openshift" -}}
{{- if .Capabilities.APIVersions.Has "security.openshift.io/v1" }}true{{ end }}
{{- end }}
