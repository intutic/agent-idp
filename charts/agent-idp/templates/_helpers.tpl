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
