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

package sandboxserver

import (
	"fmt"
	"net/netip"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/sandbox"
)

// LabelServer marks a SandboxService's server pod (the sandboxes carry LabelSandboxService).
const LabelServer = "platform.agentidp.io/sandbox-server"

// DefaultMaxUpload is the largest file an upload may carry.
const DefaultMaxUpload = 256 << 20

// sandboxUID is the sandboxes' user: a non-root id the image need not know.
const sandboxUID = 65532

// ServerName is the name of a SandboxService's server, its Service and its RBAC.
func ServerName(svc string) string { return svc + "-sandbox-server" }

// PoolName is the name of a SandboxService's SandboxTemplate and SandboxWarmPool.
func PoolName(svc string) string { return svc + "-sandboxes" }

// URL is the server's in-cluster address.
func URL(ss *platformv1beta1.SandboxService) string {
	return "http://" + ServerName(ss.Name) + "." + ss.Namespace + ".svc.cluster.local"
}

// Objects are what a SandboxService runs as.
type Objects struct {
	Template, WarmPool     *unstructured.Unstructured
	ServiceAccount         *corev1.ServiceAccount
	Role                   *rbacv1.Role
	RoleBinding            *rbacv1.RoleBinding
	Deployment             *appsv1.Deployment
	Service                *corev1.Service
	ServerNetworkPolicy    *networkingv1.NetworkPolicy
	SandboxesNetworkPolicy *networkingv1.NetworkPolicy
}

func toMap(obj any) (map[string]any, error) {
	return runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
}

// sandboxEgress is the sandboxes' egress: nothing, or DNS and the listed networks.
func sandboxEgress(cidrs []string) ([]networkingv1.NetworkPolicyEgressRule, error) {
	if len(cidrs) == 0 {
		return []networkingv1.NetworkPolicyEgressRule{}, nil
	}
	peers := make([]networkingv1.NetworkPolicyPeer, 0, len(cidrs))
	for _, c := range cidrs {
		if _, err := netip.ParsePrefix(c); err != nil {
			return nil, fmt.Errorf("egressCIDRs: %q is not a CIDR", c)
		}
		peers = append(peers, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: c}})
	}
	tcp, udp, dns := corev1.ProtocolTCP, corev1.ProtocolUDP, intstr.FromInt32(53)
	return []networkingv1.NetworkPolicyEgressRule{
		{
			To: []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"kubernetes.io/metadata.name": "kube-system"}}}},
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: &dns}, {Protocol: &tcp, Port: &dns}},
		},
		{To: peers},
	}, nil
}

// Build renders ss: the sandboxes' SandboxTemplate and zero-replica warm pool (each sandbox a
// claim on it), the server (its identity, its namespaced RBAC, its Deployment and Service) and
// the two NetworkPolicies: callers to the server, and the sandboxes' egress.
func Build(ss *platformv1beta1.SandboxService, image string) (Objects, error) {
	name, pool, ns := ServerName(ss.Name), PoolName(ss.Name), ss.Namespace
	sandboxLabels := map[string]string{LabelSandboxService: ss.Name}
	serverLabels := map[string]string{LabelServer: ss.Name}
	egress, err := sandboxEgress(ss.Spec.EgressCIDRs)
	if err != nil {
		return Objects{}, err
	}

	pod := corev1.PodSpec{
		AutomountServiceAccountToken: ptr.To(false),
		SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: ptr.To(true), RunAsUser: ptr.To(int64(sandboxUID)),
			RunAsGroup: ptr.To(int64(sandboxUID)), FSGroup: ptr.To(int64(sandboxUID)),
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
		Containers: []corev1.Container{{
			Name: ContainerName, Image: ss.Spec.Image, Command: []string{"sleep", "infinity"}, WorkingDir: Workdir,
			Env:          []corev1.EnvVar{{Name: "HOME", Value: Workdir}},
			VolumeMounts: []corev1.VolumeMount{{Name: "workspace", MountPath: Workdir}, {Name: "tmp", MountPath: "/tmp"}},
			Resources:    ss.Spec.Resources,
			SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: ptr.To(false),
				Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
		}},
		Volumes: []corev1.Volume{
			{Name: "workspace", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		},
	}
	if ss.Spec.Runtime != "" && ss.Spec.Runtime != "runc" {
		pod.RuntimeClassName = ptr.To(ss.Spec.Runtime)
	}
	podMap, err := toMap(&pod)
	if err != nil {
		return Objects{}, err
	}
	egressMaps := make([]any, 0, len(egress))
	for _, e := range egress {
		m, err := toMap(&e)
		if err != nil {
			return Objects{}, err
		}
		egressMaps = append(egressMaps, m)
	}
	template := &unstructured.Unstructured{}
	template.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
	template.SetName(pool)
	template.SetNamespace(ns)
	template.SetLabels(sandboxLabels)
	if err := unstructured.SetNestedMap(template.Object, map[string]any{
		"podTemplate": map[string]any{"metadata": map[string]any{"labels": map[string]any{LabelSandboxService: ss.Name}}, "spec": podMap},
		"service":     false,
		// No ingress: commands arrive through the API server, not the network.
		"networkPolicy": map[string]any{"ingress": []any{}, "egress": egressMaps},
	}, "spec"); err != nil {
		return Objects{}, err
	}
	warm := &unstructured.Unstructured{}
	warm.SetGroupVersionKind(sandbox.SandboxWarmPoolGVK)
	warm.SetName(pool)
	warm.SetNamespace(ns)
	warm.SetLabels(sandboxLabels)
	if err := unstructured.SetNestedMap(warm.Object, map[string]any{
		"replicas": int64(0), "sandboxTemplateRef": map[string]any{"name": pool}, "updateStrategy": map[string]any{"type": "Recreate"},
	}, "spec"); err != nil {
		return Objects{}, err
	}

	meta := func() metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: ns, Labels: serverLabels} }
	sa := &corev1.ServiceAccount{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"}, ObjectMeta: meta()}
	role := &rbacv1.Role{TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "Role"}, ObjectMeta: meta(),
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{sandbox.SandboxClaimGVK.Group}, Resources: []string{"sandboxclaims"}, Verbs: []string{"get", "list", "create", "patch"}},
			{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get", "list"}},
			{APIGroups: []string{""}, Resources: []string{"pods/exec"}, Verbs: []string{"create", "get"}},
		}}
	binding := &rbacv1.RoleBinding{TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "RoleBinding"}, ObjectMeta: meta(),
		RoleRef:  rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: name},
		Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: name, Namespace: ns}}}
	env := []corev1.EnvVar{
		{Name: "SANDBOX_NAMESPACE", Value: ns}, {Name: "SANDBOX_SERVICE", Value: ss.Name}, {Name: "SANDBOX_WARM_POOL", Value: pool},
		{Name: "SANDBOX_TENANT", Value: ss.Spec.TrueForge.TenantName},
		{Name: "SANDBOX_MAX", Value: strconv.Itoa(int(ss.Spec.MaxSandboxes))},
		{Name: "SANDBOX_IDLE_TTL", Value: strconv.Itoa(int(ss.Spec.IdleTTLSeconds))},
		{Name: "SANDBOX_MAX_UPLOAD", Value: strconv.Itoa(DefaultMaxUpload)},
	}
	dep := &appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"}, ObjectMeta: meta(),
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: serverLabels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: serverLabels},
				Spec: corev1.PodSpec{
					ServiceAccountName: name,
					SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: ptr.To(true),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
					Containers: []corev1.Container{{
						Name: "server", Image: image, Env: env,
						Ports:          []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
						ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(8080)}}},
						SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: ptr.To(false), ReadOnlyRootFilesystem: ptr.To(true),
							Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("20m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
						},
					}},
				},
			},
		},
	}
	svc := &corev1.Service{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"}, ObjectMeta: meta(),
		Spec: corev1.ServiceSpec{Selector: serverLabels, Ports: []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromInt32(8080)}}}}

	tcp, port := corev1.ProtocolTCP, intstr.FromInt32(8080)
	from := make([]networkingv1.NetworkPolicyPeer, 0, len(ss.Spec.Callers))
	for _, c := range ss.Spec.Callers {
		from = append(from, networkingv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{"kubernetes.io/metadata.name": c}}})
	}
	serverNP := &networkingv1.NetworkPolicy{
		TypeMeta: metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"}, ObjectMeta: meta(),
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: serverLabels},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			// TrueForge's sandbox client sends no credential: only the callers' namespaces get in.
			Ingress: []networkingv1.NetworkPolicyIngressRule{{From: from, Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &port}}}},
			// The server reaches only the API server (netpolicy.APIServerEgress, rendered beside).
			Egress: []networkingv1.NetworkPolicyEgressRule{},
		},
	}
	sandboxesNP := &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{Name: pool, Namespace: ns, Labels: sandboxLabels},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: sandboxLabels},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{},
			Egress:      egress,
		},
	}
	return Objects{Template: template, WarmPool: warm, ServiceAccount: sa, Role: role, RoleBinding: binding, Deployment: dep,
		Service: svc, ServerNetworkPolicy: serverNP, SandboxesNetworkPolicy: sandboxesNP}, nil
}
