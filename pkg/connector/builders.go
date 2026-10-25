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

package connector

import (
	"fmt"
	"net/url"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// LabelConnector names the RuntimeConnector a pod runs.
const LabelConnector = "platform.agentidp.io/runtime-connector"

// gatewayTokenDir is where the projected gateway token is mounted, and its TTL.
const (
	gatewayTokenDir = "/var/run/secrets/agentidp/gateway"
	gatewayTokenTTL = 3600
)

// Name is the name of everything the operator renders for connector name.
func Name(name string) string { return name + "-connector" }

// Options are what the operator renders a connector with.
type Options struct {
	Image string
	// Config is the connector's CONNECTOR_CONFIG.
	Config string
	// CredentialsVersion is the credential Secret's resourceVersion: the pod restarts when it
	// changes, so a rotated credential takes effect.
	CredentialsVersion string
	// GatewayNamespace and GatewayPodLabels select the gateway's proxy pods; GatewayAudience is
	// the audience of the token the connector presents to it.
	GatewayNamespace string
	GatewayPodLabels map[string]string
	GatewayAudience  string
}

// PodLabels select a connector's pod.
func PodLabels(name string) map[string]string {
	return map[string]string{LabelConnector: name}
}

// Objects are what a connector runs as.
type Objects struct {
	ServiceAccount *corev1.ServiceAccount
	Role           *rbacv1.Role
	RoleBinding    *rbacv1.RoleBinding
	Deployment     *appsv1.Deployment
	NetworkPolicy  *networkingv1.NetworkPolicy
}

// Build renders a connector: its ServiceAccount, the Role that lets it read its agents' sessions
// and write its own status, the binding, its Deployment and its network policy (egress to DNS,
// the gateway and the product's port; the API server's is netpolicy.APIServerEgress's).
func Build(rc *platformv1beta1.RuntimeConnector, o Options) (Objects, error) {
	name, ns := Name(rc.Name), rc.Namespace
	meta := func() metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: ns, Labels: PodLabels(rc.Name)}
	}
	port, err := endpointPort(rc.Spec.Endpoint)
	if err != nil {
		return Objects{}, err
	}
	sa := &corev1.ServiceAccount{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"}, ObjectMeta: meta(),
		AutomountServiceAccountToken: ptr.To(true)}
	role := &rbacv1.Role{TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "Role"}, ObjectMeta: meta(),
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{platformv1beta1.SchemeGroupVersion.Group}, Resources: []string{"agentsessions"}, Verbs: []string{"get"}},
			{APIGroups: []string{platformv1beta1.SchemeGroupVersion.Group}, Resources: []string{"runtimeconnectors/status"},
				ResourceNames: []string{rc.Name}, Verbs: []string{"get", "patch"}},
		}}
	binding := &rbacv1.RoleBinding{TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "RoleBinding"}, ObjectMeta: meta(),
		RoleRef:  rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: name},
		Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: name, Namespace: ns}}}

	audience := o.GatewayAudience
	if audience == "" {
		audience = "agentidp-gateway"
	}
	dep := &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: meta(),
		Spec: appsv1.DeploymentSpec{
			// spec.replicas processes under the object's daemon id: registering again keeps a
			// running task with the process that runs it, and each task goes to one claim
			// (multica-runtime-protocol.md), so they roll like any Deployment.
			Replicas: ptr.To(max(rc.Spec.Replicas, 1)),
			Selector: &metav1.LabelSelector{MatchLabels: PodLabels(rc.Name)},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: PodLabels(rc.Name),
					Annotations: map[string]string{"agentidp.io/credentials-version": o.CredentialsVersion}},
				Spec: corev1.PodSpec{
					ServiceAccountName:            name,
					TerminationGracePeriodSeconds: ptr.To(int64(30)),
					SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: ptr.To(true),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
					Containers: []corev1.Container{{
						Name:  "connector",
						Image: o.Image,
						Env: []corev1.EnvVar{
							{Name: "CONNECTOR_CONFIG", Value: o.Config},
							{Name: "CONNECTOR_TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
								LocalObjectReference: corev1.LocalObjectReference{Name: rc.Spec.CredentialsSecretRef},
								Key:                  platformv1beta1.RuntimeConnectorCredentialKey}}},
							{Name: "GATEWAY_TOKEN_FILE", Value: gatewayTokenDir + "/token"},
						},
						VolumeMounts: []corev1.VolumeMount{{Name: "gateway-token", MountPath: gatewayTokenDir, ReadOnly: true}},
						SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: ptr.To(false), ReadOnlyRootFilesystem: ptr.To(true),
							Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
						},
					}},
					Volumes: []corev1.Volume{{Name: "gateway-token", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
						Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
							Audience: audience, ExpirationSeconds: ptr.To(int64(gatewayTokenTTL)), Path: "token"}}},
					}}}},
				},
			},
		},
	}

	tcp, udp := corev1.ProtocolTCP, corev1.ProtocolUDP
	dns, gw, product := intstr.FromInt32(53), intstr.FromInt32(80), intstr.FromInt32(port)
	np := &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: meta(),
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: PodLabels(rc.Name)},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				{
					To: []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"kubernetes.io/metadata.name": "kube-system"}}}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: &dns}, {Protocol: &tcp, Port: &dns}},
				},
				{
					To: []networkingv1.NetworkPolicyPeer{{
						NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": o.GatewayNamespace}},
						PodSelector:       &metav1.LabelSelector{MatchLabels: o.GatewayPodLabels},
					}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &gw}},
				},
				// The product's server: a NetworkPolicy names no host, so this is its port, anywhere.
				{Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &product}}},
			},
		},
	}
	return Objects{ServiceAccount: sa, Role: role, RoleBinding: binding, Deployment: dep, NetworkPolicy: np}, nil
}

// endpointPort is the TCP port endpoint is served on.
func endpointPort(endpoint string) (int32, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return 0, fmt.Errorf("endpoint %q: %w", endpoint, err)
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n <= 0 || n > 65535 {
			return 0, fmt.Errorf("endpoint %q has no valid port", endpoint)
		}
		return int32(n), nil
	}
	switch u.Scheme {
	case "https":
		return 443, nil
	case "http":
		return 80, nil
	}
	return 0, fmt.Errorf("endpoint %q is neither http nor https", endpoint)
}
