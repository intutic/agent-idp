/*
Copyright 2026 Agent-IDP Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package inference renders what routes a ModelPool through the Gateway API Inference Extension
// (routing.mode InferencePool): an InferencePool over the pool's serving pods; llm-d's endpoint
// picker (EPP), which the Gateway asks for a replica per request; and the pool's route on the
// shared Gateway, guarded by a per-pool API key only the model router holds. The shapes follow
// llm-d-router's own llm-d-router-gateway chart at the pinned version, rendered by the operator
// so each pool owns its objects and they go with it.
package inference

import (
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"github.com/intutic/agent-idp/pkg/gateway"
)

// Group and kinds of the Gateway API Inference Extension.
const (
	Group             = "inference.networking.k8s.io"
	KindInferencePool = "InferencePool"
)

// InferencePoolGVK is the InferencePool kind the pinned extension serves.
var InferencePoolGVK = schema.GroupVersionKind{Group: Group, Version: "v1", Kind: KindInferencePool}

// The endpoint picker's ports, as its image serves them.
const (
	EPPGRPCPort    int32 = 9002
	EPPHealthPort  int32 = 9003
	EPPMetricsPort int32 = 9090
)

// LabelEndpointPicker marks an endpoint picker's pods with the pool they pick for; the chart's
// gateway egress policy admits the proxy to pods carrying it.
const LabelEndpointPicker = "platform.agentidp.io/endpoint-picker"

// APIKeySecretKey is the key of the pool's route-key Secret, read by the Gateway's API-key policy.
const APIKeySecretKey = "model-router"

// Pool is what the builders need about one ModelPool in InferencePool mode.
type Pool struct {
	Namespace, Name string
	// PodLabels select the pool's serving pods (the platform's model-pool label).
	PodLabels map[string]string
	// TargetPort is the engine's serving port.
	TargetPort int32
	// FailureMode is FailOpen or FailClose.
	FailureMode string
	// Resources size the picker container; nil uses DefaultResources.
	Resources *corev1.ResourceRequirements
	// Image is the endpoint picker image.
	Image string
	// Disaggregated picks a prefill and a decode replica per request (llm-d's P/D profile) over
	// replicas labelled llm-d.ai/role prefill and decode.
	Disaggregated bool
}

// Canary is the pool a primary's route sends a share of its requests to.
type Canary struct {
	// Name is the canary pool's InferencePool.
	Name string
	// WeightPercent is the canary's share, 1–99.
	WeightPercent int32
}

// InferencePoolName is the InferencePool of pool; EPPName its endpoint picker's objects.
func InferencePoolName(pool string) string { return pool }
func EPPName(pool string) string           { return pool + "-epp" }

// RouteName, AuthPolicyName and APIKeySecretName name the pool's route on the shared Gateway, the
// policy requiring the router's key on it, and the Secret holding that key.
func RouteName(pool string) string        { return pool + "-model-route" }
func AuthPolicyName(pool string) string   { return pool + "-model-route-auth" }
func APIKeySecretName(pool string) string { return pool + "-model-route-key" }

// Path is the pool's path prefix on the shared Gateway.
func Path(namespace, pool string) string { return fmt.Sprintf("/models/%s/%s/", namespace, pool) }

// Endpoint is the OpenAI-compatible base URL the model router calls the pool at.
func Endpoint(gatewayName, gatewayNamespace, namespace, pool string) string {
	return fmt.Sprintf("http://%s.%s.svc.cluster.local%sv1", gatewayName, gatewayNamespace, Path(namespace, pool))
}

// DefaultResources is the picker's sizing when the pool sets none: llm-d's chart asks for 8 CPU
// and 8Gi, sized for production fleets; one pool's picker needs a fraction of that.
func DefaultResources() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
		Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
	}
}

func eppLabels(pool string) map[string]string { return map[string]string{LabelEndpointPicker: pool} }

// BuildInferencePool renders the pool's InferencePool: its serving pods on the engine port, picked
// by its endpoint picker.
func BuildInferencePool(p Pool) (*unstructured.Unstructured, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(InferencePoolGVK)
	u.SetNamespace(p.Namespace)
	u.SetName(InferencePoolName(p.Name))
	labels := make(map[string]any, len(p.PodLabels))
	for k, v := range p.PodLabels {
		labels[k] = v
	}
	failureMode := p.FailureMode
	if failureMode == "" {
		failureMode = "FailOpen"
	}
	err := unstructured.SetNestedMap(u.Object, map[string]any{
		"selector":    map[string]any{"matchLabels": labels},
		"targetPorts": []any{map[string]any{"number": int64(p.TargetPort)}},
		"appProtocol": "http",
		"endpointPickerRef": map[string]any{
			"name": EPPName(p.Name), "port": map[string]any{"number": int64(EPPGRPCPort)}, "failureMode": failureMode,
		},
	}, "spec")
	return u, err
}

// eppConfig is llm-d's default scheduling profile: queue depth and KV-cache use (weight 2 each)
// and prefix-cache hits (3), read from each replica's /metrics.
const eppConfig = `apiVersion: llm-d.ai/v1
kind: EndpointPickerConfig
plugins:
- type: queue-scorer
- type: kv-cache-utilization-scorer
- type: prefix-cache-scorer
- type: metrics-data-source
  parameters:
    scheme: "http"
    path: "/metrics"
- type: core-metrics-extractor
schedulingProfiles:
- name: default
  plugins:
  - pluginRef: queue-scorer
    weight: 2
  - pluginRef: kv-cache-utilization-scorer
    weight: 2
  - pluginRef: prefix-cache-scorer
    weight: 3
`

// pdEPPConfig is llm-d's P/D profile (llm-d-router v1.0.0 deploy/config/pd-epp-config.yaml, with
// the same metrics data source as eppConfig): a request whose prompt is not mostly cached already
// goes to a prefill replica first, then to a decode replica, each chosen on prefix-cache hits and
// queue depth among replicas of its role.
const pdEPPConfig = `apiVersion: llm-d.ai/v1
kind: EndpointPickerConfig
plugins:
- type: approx-prefix-cache-producer
  parameters:
    maxPrefixTokensToMatch: 16384
    lruCapacityPerServer: 31250
- type: prefix-cache-scorer
- type: queue-scorer
- type: prefill-filter
- type: decode-filter
- type: max-score-picker
- type: disagg-profile-handler
  parameters:
    deciders:
      prefill: prefix-based-pd-decider
- type: prefix-based-pd-decider
  parameters:
    nonCachedTokens: 16
- type: metrics-data-source
  parameters:
    scheme: "http"
    path: "/metrics"
- type: core-metrics-extractor
schedulingProfiles:
- name: prefill
  plugins:
  - pluginRef: prefill-filter
  - pluginRef: max-score-picker
  - pluginRef: prefix-cache-scorer
    weight: 2
  - pluginRef: queue-scorer
    weight: 1
- name: decode
  plugins:
  - pluginRef: decode-filter
  - pluginRef: max-score-picker
  - pluginRef: prefix-cache-scorer
    weight: 2
  - pluginRef: queue-scorer
    weight: 1
`

// BuildEPP renders the endpoint picker: its ConfigMap, ServiceAccount, Role and RoleBinding (read
// the pool's pods and InferencePools, and the llm-d objectives it watches), Service and
// Deployment. One active replica: the picker's prefix-cache state is in memory.
func BuildEPP(p Pool) (*corev1.ConfigMap, *corev1.ServiceAccount, *rbacv1.Role, *rbacv1.RoleBinding, *corev1.Service, *appsv1.Deployment) {
	name, ns, labels := EPPName(p.Name), p.Namespace, eppLabels(p.Name)
	meta := func() metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels} }
	cm := &corev1.ConfigMap{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}, ObjectMeta: meta(),
		Data: map[string]string{"plugins.yaml": eppConfigOf(p)}}
	sa := &corev1.ServiceAccount{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"}, ObjectMeta: meta()}
	read := []string{"get", "list", "watch"}
	role := &rbacv1.Role{TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "Role"}, ObjectMeta: meta(),
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: read},
			{APIGroups: []string{Group}, Resources: []string{"inferencepools"}, Verbs: read},
			{APIGroups: []string{"llm-d.ai"}, Resources: []string{"inferenceobjectives", "inferencemodelrewrites"}, Verbs: read},
		}}
	binding := &rbacv1.RoleBinding{TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "RoleBinding"}, ObjectMeta: meta(),
		Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: name, Namespace: ns}},
		RoleRef:  rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: name}}
	svc := &corev1.Service{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"}, ObjectMeta: meta(),
		Spec: corev1.ServiceSpec{Selector: labels, Ports: []corev1.ServicePort{
			{Name: "grpc-ext-proc", Port: EPPGRPCPort, TargetPort: intstr.FromInt32(EPPGRPCPort), AppProtocol: ptr.To("kubernetes.io/h2c")},
			{Name: "http-metrics", Port: EPPMetricsPort, TargetPort: intstr.FromInt32(EPPMetricsPort)},
		}}}
	resources := DefaultResources()
	if p.Resources != nil {
		resources = *p.Resources
	}
	// The picker's gRPC health service answers "readiness" and "liveness" (llm-d-router v1.0's own
	// chart probes those names; with leader election off, as here, both report the same state).
	probe := func(service string) *corev1.Probe {
		return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{GRPC: &corev1.GRPCAction{Port: EPPHealthPort, Service: ptr.To(service)}}}
	}
	readiness := probe("readiness")
	readiness.PeriodSeconds = 2
	liveness := probe("liveness")
	liveness.InitialDelaySeconds, liveness.PeriodSeconds = 5, 10
	dep := &appsv1.Deployment{TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"}, ObjectMeta: meta(),
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					ServiceAccountName:            name,
					TerminationGracePeriodSeconds: ptr.To(int64(130)),
					SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: ptr.To(true),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
					Containers: []corev1.Container{{
						Name: "epp", Image: p.Image,
						Args: []string{
							"--pool-name", InferencePoolName(p.Name), "--pool-namespace", ns, "--pool-group", Group,
							"--zap-encoder", "json", "--config-file", "/config/plugins.yaml",
							"--grpc-health-port", fmt.Sprint(EPPHealthPort), "--tracing=false",
							// The picker's metrics are its per-priority request counts and scheduling
							// latencies. Their token check needs the picker's account to review tokens
							// cluster-wide, which a per-pool picker should not hold, so /metrics stays
							// unreadable with it on. The picker's NetworkPolicy admits no one to the
							// metrics port; reaching it takes port-forward rights or a policy of one's own.
							"--metrics-endpoint-auth=false",
						},
						Env: []corev1.EnvVar{
							{Name: "NAMESPACE", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}}},
							{Name: "POD_NAME", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}},
						},
						Ports: []corev1.ContainerPort{
							{Name: "grpc", ContainerPort: EPPGRPCPort}, {Name: "grpc-health", ContainerPort: EPPHealthPort}, {Name: "metrics", ContainerPort: EPPMetricsPort},
						},
						Resources:      resources,
						ReadinessProbe: readiness,
						LivenessProbe:  liveness,
						SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: ptr.To(false), ReadOnlyRootFilesystem: ptr.To(true),
							Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
						VolumeMounts: []corev1.VolumeMount{{Name: "config", MountPath: "/config", ReadOnly: true}, {Name: "tmp", MountPath: "/tmp"}},
					}},
					Volumes: []corev1.Volume{
						{Name: "config", VolumeSource: corev1.VolumeSource{
							ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: name}}}},
						// The root filesystem is read-only; scratch space for the picker's process.
						{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					},
				},
			},
		}}
	return cm, sa, role, binding, svc, dep
}

// BuildEPPNetworkPolicy admits the Gateway's proxy (gatewayPodLabels, in gatewayNamespace) to the
// picker's ext-proc port, and lets the picker resolve DNS and read its pool's pods' metrics on
// the serving port. Its API-server access is a separate policy (pkg/netpolicy.APIServerEgress),
// since only a CNI-specific or CIDR rule can express it.
func BuildEPPNetworkPolicy(p Pool, gatewayNamespace string, gatewayPodLabels map[string]string) *networkingv1.NetworkPolicy {
	tcp, udp := corev1.ProtocolTCP, corev1.ProtocolUDP
	grpc, serving, dns := intstr.FromInt32(EPPGRPCPort), intstr.FromInt32(p.TargetPort), intstr.FromInt32(53)
	return &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{Name: EPPName(p.Name), Namespace: p.Namespace},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: eppLabels(p.Name)},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{
				From: []networkingv1.NetworkPolicyPeer{{
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": gatewayNamespace}},
					PodSelector:       &metav1.LabelSelector{MatchLabels: gatewayPodLabels},
				}},
				Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &grpc}},
			}},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				{
					To: []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"kubernetes.io/metadata.name": "kube-system"}}}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: &dns}, {Protocol: &tcp, Port: &dns}},
				},
				{
					To:    []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: p.PodLabels}}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &serving}},
				},
			},
		},
	}
}

// BuildRoute renders the pool's route on the shared Gateway: Path(namespace, pool) rewritten to
// "/" and sent to the pool's InferencePool, or split by weight with its canary's.
func BuildRoute(gatewayName, gatewayNamespace, namespace, pool string, canary *Canary) (*unstructured.Unstructured, error) {
	if gatewayName == "" {
		return nil, fmt.Errorf("BuildRoute: gatewayName must not be empty")
	}
	backend := func(name string, weight int32) map[string]any {
		return map[string]any{"group": Group, "kind": KindInferencePool, "name": name, "weight": int64(weight)}
	}
	backends := []any{backend(InferencePoolName(pool), 100)}
	if canary != nil {
		backends = []any{backend(InferencePoolName(pool), 100-canary.WeightPercent), backend(canary.Name, canary.WeightPercent)}
	}
	parent := map[string]any{"group": "gateway.networking.k8s.io", "kind": "Gateway", "name": gatewayName}
	if gatewayNamespace != "" && gatewayNamespace != namespace {
		parent["namespace"] = gatewayNamespace
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gateway.HTTPRouteGVK)
	u.SetNamespace(namespace)
	u.SetName(RouteName(pool))
	err := unstructured.SetNestedMap(u.Object, map[string]any{
		"parentRefs": []any{parent},
		"rules": []any{map[string]any{
			"matches": []any{map[string]any{"path": map[string]any{"type": "PathPrefix", "value": Path(namespace, pool)}}},
			"filters": []any{map[string]any{"type": "URLRewrite", "urlRewrite": map[string]any{
				"path": map[string]any{"type": "ReplacePrefixMatch", "replacePrefixMatch": "/"}}}},
			"backendRefs": backends,
			// Generation is slow: llm-d's chart allows five minutes.
			"timeouts": map[string]any{"request": "300s"},
		}},
	}, "spec")
	return u, err
}

// BuildAuthPolicy requires the model router's key (Authorization: Bearer, the Secret
// APIKeySecretName) on the pool's route: the Gateway is reachable from any namespace, the pool
// only from the router, as it is through its own Service.
func BuildAuthPolicy(namespace, pool string) (*unstructured.Unstructured, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gateway.AgentgatewayPolicyGVK)
	u.SetNamespace(namespace)
	u.SetName(AuthPolicyName(pool))
	err := unstructured.SetNestedMap(u.Object, map[string]any{
		"targetRefs": []any{map[string]any{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute", "name": RouteName(pool)}},
		"traffic": map[string]any{"apiKeyAuthentication": map[string]any{
			"mode": "Strict", "secretRef": map[string]any{"name": APIKeySecretName(pool)},
		}},
	}, "spec")
	return u, err
}

// PoolAccepted reads an InferencePool's Accepted and ResolvedRefs conditions for its first parent.
func PoolAccepted(u *unstructured.Unstructured) (bool, string) {
	parents, _, _ := unstructured.NestedSlice(u.Object, "status", "parents")
	if len(parents) == 0 {
		return false, "no Gateway has picked the InferencePool up yet"
	}
	parent, _ := parents[0].(map[string]any)
	conditions, _ := parent["conditions"].([]any)
	for _, want := range []string{"Accepted", "ResolvedRefs"} {
		found := false
		for _, c := range conditions {
			cm, _ := c.(map[string]any)
			if cm["type"] == want {
				found = true
				if cm["status"] != "True" {
					msg, _ := cm["message"].(string)
					return false, want + ": " + msg
				}
			}
		}
		if !found {
			return false, want + " not reported yet"
		}
	}
	return true, ""
}

func eppConfigOf(p Pool) string {
	if p.Disaggregated {
		return pdEPPConfig
	}
	return eppConfig
}
