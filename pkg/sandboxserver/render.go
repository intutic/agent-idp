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
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/gateway"
	"github.com/intutic/agent-idp/pkg/netpolicy"
	"github.com/intutic/agent-idp/pkg/sandbox"
	"github.com/intutic/agent-idp/pkg/sandboxexec"
	"github.com/intutic/agent-idp/pkg/substrate"
)

// LabelServer marks a SandboxService's server pod (the sandboxes carry LabelSandboxService).
const LabelServer = "platform.agentidp.io/sandbox-server"

// LabelNATS marks a SandboxService's Code Mode NATS pod.
const LabelNATS = "platform.agentidp.io/sandbox-nats"

// NATS's ports: the sandboxes' relays connect to the plain one, as the restricted sandbox user;
// TrueForge to the WebSocket one, as the trueforge user.
const (
	NATSPort          = 4222
	NATSWebSocketPort = 4223
)

// NATSPasswordKeys are the keys of NATSSecretName's Secret: each NATS user's password, which
// only a connection that presents it needs (none does: each listener has its own user).
var NATSPasswordKeys = [2]string{"trueforge-password", "sandbox-password"}

// natsConfig gives each listener its own user: a connection without credentials on the plain
// port is a sandbox (requests to Code Mode subjects, and their replies, only), on the WebSocket
// port TrueForge. The passwords come from the environment.
const natsConfig = `port: 4222
http_port: 8222
authorization {
  users: [
    {user: trueforge, password: $TRUEFORGE_PASSWORD, permissions: {publish: ">", subscribe: ">"}}
    {user: sandbox, password: $SANDBOX_PASSWORD, permissions: {publish: {allow: ["sandbox.bridge.*.mcp"]}, subscribe: {allow: ["_INBOX.>"]}}}
  ]
}
no_auth_user: sandbox
websocket {
  port: 4223
  no_tls: true
  no_auth_user: trueforge
}
`

// DefaultMaxUpload is the largest file an upload may carry.
const DefaultMaxUpload = 256 << 20

// sandboxUID is the sandboxes' user: a non-root id the image need not know.
const sandboxUID = 65532

// TokenKey is the key of the token in TokenSecretName's Secret.
const TokenKey = "token"

const (
	execBinDir   = "/opt/agentidp"
	execTokenDir = "/var/run/agentidp/sandbox"
	apiKeysDir   = "/var/run/agentidp/api-keys"
)

// Options are what a SandboxService is rendered with.
type Options struct {
	// ServerImage is cmd/sandbox-server's image; ExecImage cmd/sandbox-exec's.
	ServerImage, ExecImage string
	// GatewayName and GatewayNamespace locate the shared Gateway an exposed service is served on.
	GatewayName, GatewayNamespace string
	// NATSImage is the NATS server a codeMode service runs.
	NATSImage string
	// Substrate, when set, keeps the sandboxes as Agent Substrate actors: no SandboxTemplate,
	// warm pool or sandbox NetworkPolicy is rendered.
	Substrate *SubstrateOptions
	// AssignedIDs leaves pods' user, group and fsGroup to the cluster: OpenShift's restricted
	// SecurityContextConstraints assign them from the namespace's range and refuse any other.
	AssignedIDs bool
	// RuntimeClassNames maps spec.runtime to the RuntimeClass this cluster serves it under
	// (SANDBOX_RUNTIME_CLASS_NAMES, as for agents); an unmapped runtime names its RuntimeClass.
	RuntimeClassNames map[string]string
	// RuntimeClassName, when set, is the RuntimeClass of the service's agent-sandbox SandboxClass,
	// used as written in place of spec.runtime.
	RuntimeClassName string
	// External, when set, keeps the sandboxes as an external provider's objects (the Sandbox
	// Provider Contract): no SandboxTemplate or warm pool is rendered; the sandboxes'
	// NetworkPolicy still is, selecting the pods the provider labels.
	External *ExternalOptions
}

// ExternalOptions are a service's on an external SandboxClass.
type ExternalOptions struct {
	// Config is what the server creates each sandbox object from; Build adds user and resources.
	Config ExternalConfig
	// Resource is the sandbox kind's plural resource, for the server's Role.
	Resource string
}

// RuntimeClass is the sandboxes' RuntimeClass for rt: the class's when the service names one,
// else none for runc, else the cluster's name for rt.
func (o Options) RuntimeClass(rt string) *string {
	if o.RuntimeClassName != "" {
		return ptr.To(o.RuntimeClassName)
	}
	if rt == "" || rt == "runc" {
		return nil
	}
	if name := o.RuntimeClassNames[rt]; name != "" {
		return ptr.To(name)
	}
	return ptr.To(rt)
}

// ids is a pod security context's user, group and fsGroup: sandboxUID, or none where the cluster
// assigns them.
func (o Options) ids(sc *corev1.PodSecurityContext, fsGroup bool) *corev1.PodSecurityContext {
	if !o.AssignedIDs {
		sc.RunAsUser, sc.RunAsGroup = ptr.To(int64(sandboxUID)), ptr.To(int64(sandboxUID))
		if fsGroup {
			sc.FSGroup = ptr.To(int64(sandboxUID))
		}
	}
	return sc
}

// SubstrateOptions are a service's on a Substrate SandboxClass.
type SubstrateOptions struct {
	// Template is the service's current ActorTemplate (BuildActorTemplate).
	Template string
	// RelayURL is the relay to the router, served on RelayPort in RelayNamespace by the relay
	// Deployment's pods (or the operator's, when it serves the relay in process).
	RelayURL       string
	RelayNamespace string
	RelayPort      int32
	// Native, for a Native service, carries the template inputs its server builds per-image
	// templates from (ExecImage, WorkerPool, SnapshotLocation); Build fills in the rest.
	Native *NativeActorsConfig
}

// The server's Substrate credentials: projected tokens for ate-api and the relay, and the
// servicedns trust bundle ate-api serves under.
const (
	substrateCredsDir = "/var/run/agentidp/substrate"
	apiTokenPath      = substrateCredsDir + "/api-token"
	relayTokenPath    = substrateCredsDir + "/relay-token"
	substrateCAPath   = substrateCredsDir + "/ca.pem"
)

// NATSName is the name of a codeMode service's NATS: its Deployment, Service, ConfigMap and policy.
func NATSName(svc string) string { return svc + "-nats" }

// NATSSecretName is the Secret holding its users' passwords.
func NATSSecretName(svc string) string { return svc + "-nats-users" }

// CodeModeURL is where TrueForge connects for Code Mode.
func CodeModeURL(ss *platformv1beta1.SandboxService) string {
	return fmt.Sprintf("ws://%s.%s.svc.cluster.local:%d", NATSName(ss.Name), ss.Namespace, NATSWebSocketPort)
}

// ServerName is the name of a SandboxService's server, its Service and its RBAC.
func ServerName(svc string) string { return svc + "-sandbox-server" }

// PoolName is the name of a SandboxService's SandboxTemplate and SandboxWarmPool.
func PoolName(svc string) string { return svc + "-sandboxes" }

// TokenSecretName is the Secret holding the token the server presents to its sandboxes' daemons.
func TokenSecretName(svc string) string { return svc + "-sandbox-token" }

// URL is the server's in-cluster address.
func URL(ss *platformv1beta1.SandboxService) string {
	return "http://" + ServerName(ss.Name) + "." + ss.Namespace + ".svc.cluster.local"
}

// RoutePath is an exposed service's path on the shared Gateway.
func RoutePath(namespace, svc string) string { return "/sandbox/" + namespace + "/" + svc }

// ExternalURL is an exposed service's address on the shared Gateway.
func ExternalURL(o Options, namespace, svc string) string {
	return "http://" + o.GatewayName + "." + o.GatewayNamespace + ".svc.cluster.local" + RoutePath(namespace, svc) + "/"
}

// ServiceAccountSubject is a service account's token subject.
func ServiceAccountSubject(sa platformv1beta1.SandboxServiceAccount) string {
	return "system:serviceaccount:" + sa.Namespace + ":" + sa.Name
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
	// Route is the Gateway route of an exposed service; nil otherwise.
	Route *unstructured.Unstructured
	// NATS is a codeMode service's NATS; nil otherwise.
	NATS *NATSObjects
}

// NATSObjects are a codeMode service's NATS. Its users' Secret (NATSSecretName) is the
// reconciler's to mint.
type NATSObjects struct {
	Config        *corev1.ConfigMap
	Deployment    *appsv1.Deployment
	Service       *corev1.Service
	NetworkPolicy *networkingv1.NetworkPolicy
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
	return []networkingv1.NetworkPolicyEgressRule{netpolicy.DNSEgress(), {To: peers}}, nil
}

// sandboxWorkdirs are a sandbox container's working directory and the daemon's: a Native sandbox
// runs commands in its image's own WORKDIR, as Docker does and Harbor's tasks expect (/workspace
// stays its writable home); a TrueForge sandbox works in /workspace.
func sandboxWorkdirs(native *platformv1beta1.SandboxServiceNative) (workingDir, execWorkdir string) {
	if native != nil {
		return "", "."
	}
	return Workdir, Workdir
}

// nativeActors completes cfg for ss: its sandboxes' size, user and egress.
func (o Options) nativeActors(ss *platformv1beta1.SandboxService, cfg NativeActorsConfig) NativeActorsConfig {
	cpu, mem := actorLimits(ss.Spec.Resources)
	cfg.CPU, cfg.Memory = cpu.String(), mem.String()
	native := ss.Spec.Native
	if native.User != platformv1beta1.SandboxUserRoot {
		cfg.RunAs = strconv.Itoa(sandboxUID)
	}
	cfg.Internet = native.Egress == platformv1beta1.SandboxEgressInternet
	if native.Gateway {
		cfg.GatewayHost = o.GatewayName + "." + o.GatewayNamespace + ".svc.cluster.local"
	}
	return cfg
}

// nativeEgress adds a Native service's internet and gateway egress to the sandboxes' egress rules.
func (o Options) nativeEgress(native *platformv1beta1.SandboxServiceNative,
	egress []networkingv1.NetworkPolicyEgressRule) []networkingv1.NetworkPolicyEgressRule {
	if native == nil || (native.Egress != platformv1beta1.SandboxEgressInternet && !native.Gateway) {
		return egress
	}
	if len(egress) == 0 {
		egress = append(egress, netpolicy.DNSEgress())
	}
	if native.Egress == platformv1beta1.SandboxEgressInternet {
		egress = append(egress, netpolicy.InternetEgress())
	}
	if native.Gateway {
		egress = append(egress, networkingv1.NetworkPolicyEgressRule{To: []networkingv1.NetworkPolicyPeer{o.gatewayPeer()}})
	}
	return egress
}

// gatewayPeer selects the shared Gateway's proxy pods.
func (o Options) gatewayPeer() networkingv1.NetworkPolicyPeer {
	return networkingv1.NetworkPolicyPeer{
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": o.GatewayNamespace}},
		PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{gateway.PodLabelGatewayName: o.GatewayName}},
	}
}

// sandboxSecurity is a sandbox pod's security context and its container's: the platform's sandbox
// user without privileges, or, for a Native service's Root sandboxes, user 0 with the runtime's
// default capabilities and never privileged (task images that install packages need it; the
// reconciler allows it only on a Sandboxed runtime).
func (o Options) sandboxSecurity(native *platformv1beta1.SandboxServiceNative,
	nonRoot *corev1.SecurityContext) (*corev1.PodSecurityContext, *corev1.SecurityContext) {
	seccomp := &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}
	if native != nil && native.User == platformv1beta1.SandboxUserRoot {
		return &corev1.PodSecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0)), SeccompProfile: seccomp},
			&corev1.SecurityContext{AllowPrivilegeEscalation: ptr.To(false)}
	}
	return o.ids(&corev1.PodSecurityContext{RunAsNonRoot: ptr.To(true), SeccompProfile: seccomp}, true), nonRoot
}

// nativeRules are a Native server's extra Role rules: each sandbox is a Sandbox of its own, made
// from the template with the caller's image (a claim on the one-image warm pool cannot vary it).
func nativeRules(native *platformv1beta1.SandboxServiceNative) []rbacv1.PolicyRule {
	if native == nil {
		return nil
	}
	return []rbacv1.PolicyRule{
		{APIGroups: []string{sandbox.SandboxGVK.Group}, Resources: []string{"sandboxes"}, Verbs: []string{"get", "list", "create", "patch", "delete"}},
		{APIGroups: []string{sandbox.SandboxTemplateGVK.Group}, Resources: []string{"sandboxtemplates"}, Verbs: []string{"get"}},
	}
}

// nativeEnv is a Native server's extra settings: the service's image and the allowed prefixes.
func nativeEnv(ss *platformv1beta1.SandboxService) []corev1.EnvVar {
	if ss.Spec.Native == nil {
		return nil
	}
	env := []corev1.EnvVar{{Name: "SANDBOX_DEFAULT_IMAGE", Value: ss.Spec.Image},
		{Name: "SANDBOX_NATIVE_IMAGES", Value: strings.Join(ss.Spec.Native.Images, ",")}}
	if ss.Spec.Native.Docker {
		env = append(env, corev1.EnvVar{Name: "SANDBOX_NATIVE_DOCKER", Value: "true"})
	}
	return env
}

// substrateServer is a server's settings on a Substrate class: the actors' template, Substrate's
// API and the relay, the credentials for both, and egress to them alone.
func substrateServer(ss *platformv1beta1.SandboxService, o Options, env []corev1.EnvVar, mounts []corev1.VolumeMount,
	volumes []corev1.Volume) ([]corev1.EnvVar, []corev1.VolumeMount, []corev1.Volume, []networkingv1.NetworkPolicyEgressRule, error) {
	s, native, tcp := o.Substrate, ss.Spec.Native, corev1.ProtocolTCP
	env = slices.DeleteFunc(env, func(e corev1.EnvVar) bool { return e.Name == "SANDBOX_WARM_POOL" })
	env = append(env, corev1.EnvVar{Name: "SANDBOX_SUBSTRATE_TEMPLATE", Value: s.Template},
		corev1.EnvVar{Name: "SANDBOX_SUBSTRATE_CA_FILE", Value: substrateCAPath},
		corev1.EnvVar{Name: "SANDBOX_SUBSTRATE_API_TOKEN_FILE", Value: apiTokenPath},
		corev1.EnvVar{Name: "SANDBOX_SUBSTRATE_RELAY_URL", Value: s.RelayURL},
		corev1.EnvVar{Name: "SANDBOX_SUBSTRATE_RELAY_TOKEN_FILE", Value: relayTokenPath})
	if native != nil && s.Native != nil {
		raw, err := json.Marshal(o.nativeActors(ss, *s.Native))
		if err != nil {
			return nil, nil, nil, nil, err
		}
		env = append(env, corev1.EnvVar{Name: "SANDBOX_SUBSTRATE_NATIVE", Value: string(raw)})
	}
	mounts = append(mounts, corev1.VolumeMount{Name: "substrate", MountPath: substrateCredsDir, ReadOnly: true})
	token := func(audience, path string) corev1.VolumeProjection {
		return corev1.VolumeProjection{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
			Audience: audience, ExpirationSeconds: ptr.To(int64(3600)), Path: path}}
	}
	volumes = append(volumes, corev1.Volume{Name: "substrate", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
		Sources: []corev1.VolumeProjection{
			token(substrate.APIAudience, "api-token"),
			token(substrate.RelayAudience, "relay-token"),
			{ClusterTrustBundle: &corev1.ClusterTrustBundleProjection{SignerName: ptr.To(substrate.ServiceDNSSigner), Path: "ca.pem",
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{substrate.TrustBundleSelector: "live"}}}},
		}}}})
	https, relayPort := intstr.FromInt32(443), intstr.FromInt32(s.RelayPort)
	namespaced := func(ns string, pods map[string]string) networkingv1.NetworkPolicyPeer {
		return networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": ns}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: pods}}
	}
	serverEgress := []networkingv1.NetworkPolicyEgressRule{netpolicy.DNSEgress(),
		{To: []networkingv1.NetworkPolicyPeer{namespaced(substrate.Namespace, map[string]string{"app": "ate-api-server"})},
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &https}}},
		{To: []networkingv1.NetworkPolicyPeer{relayPeer(s.RelayNamespace)},
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &relayPort}}},
	}
	return env, mounts, volumes, serverEgress, nil
}

// externalize turns objs into an external class's: the provider makes the machines, so no
// SandboxTemplate or warm pool; the server gets a Role on the provider's sandbox kind alone and its
// setting (SANDBOX_EXTERNAL) in place of the warm pool's.
func externalize(ss *platformv1beta1.SandboxService, e *ExternalOptions, objs *Objects, podLabels map[string]string) error {
	if ss.Spec.CodeMode {
		return fmt.Errorf("codeMode is not part of the Sandbox Provider Contract: an external class's sandboxes run no NATS relay")
	}
	setting, err := externalEnv(ss, e, podLabels)
	if err != nil {
		return err
	}
	objs.Template, objs.WarmPool = nil, nil
	gv, _ := schema.ParseGroupVersion(e.Config.APIVersion)
	objs.Role.Rules = []rbacv1.PolicyRule{
		{APIGroups: []string{gv.Group}, Resources: []string{e.Resource}, Verbs: []string{"get", "list", "create", "patch", "delete"}},
	}
	c := &objs.Deployment.Spec.Template.Spec.Containers[0]
	c.Env = append(slices.DeleteFunc(c.Env, func(e corev1.EnvVar) bool { return e.Name == "SANDBOX_WARM_POOL" }), setting)
	return nil
}

// externalEnv is an external class's server setting (SANDBOX_EXTERNAL): the provider's kind and
// template, and what each sandbox object carries for the service.
func externalEnv(ss *platformv1beta1.SandboxService, e *ExternalOptions, podLabels map[string]string) (corev1.EnvVar, error) {
	cfg := e.Config
	cfg.TokenSecretName = TokenSecretName(ss.Name)
	cfg.PodLabels = podLabels
	if ss.Spec.Native != nil {
		cfg.User = ss.Spec.Native.User
	}
	if r := ss.Spec.Resources; r.Limits != nil || r.Requests != nil {
		m, err := toMap(&r)
		if err != nil {
			return corev1.EnvVar{}, err
		}
		cfg.Resources = m
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return corev1.EnvVar{}, err
	}
	return corev1.EnvVar{Name: "SANDBOX_EXTERNAL", Value: string(raw)}, nil
}

// Build renders ss: the sandboxes' SandboxTemplate and zero-replica warm pool (each sandbox a
// claim on it, its main process the exec daemon), the server (its identity, its namespaced RBAC,
// its Deployment and Service), the two NetworkPolicies (callers, and when exposed the Gateway, to
// the server; only the server to the sandboxes' daemons, and the sandboxes' egress) and, when
// exposed, its Gateway route. The token Secret (TokenSecretName) is the reconciler's to mint.
func Build(ss *platformv1beta1.SandboxService, o Options) (Objects, error) {
	name, pool, ns := ServerName(ss.Name), PoolName(ss.Name), ss.Namespace
	// Fresh maps at every use: the applier stamps its managed label into an object's labels, and a
	// map shared with a selector would carry it into the selector too (and then select no pod).
	sandboxLabels := func() map[string]string { return map[string]string{LabelSandboxService: ss.Name} }
	serverLabels := func() map[string]string { return map[string]string{LabelServer: ss.Name} }
	egress, err := sandboxEgress(ss.Spec.EgressCIDRs)
	if err != nil {
		return Objects{}, err
	}
	native := ss.Spec.Native
	egress = o.nativeEgress(native, egress)
	natsLabels := func() map[string]string { return map[string]string{LabelNATS: ss.Name} }
	natsPort, natsWSPort := intstr.FromInt32(NATSPort), intstr.FromInt32(NATSWebSocketPort)
	if ss.Spec.CodeMode {
		if o.NATSImage == "" {
			return Objects{}, fmt.Errorf("codeMode runs a NATS, and this operator has no NATS image (SANDBOX_NATS_IMAGE)")
		}
		tcp := corev1.ProtocolTCP
		if len(ss.Spec.EgressCIDRs) == 0 { // the relay finds the NATS by name
			egress = append(egress, netpolicy.DNSEgress())
		}
		egress = append(egress, networkingv1.NetworkPolicyEgressRule{
			To:    []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: natsLabels()}}},
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &natsPort}},
		})
	}
	if ss.Spec.CodeMode && o.Substrate != nil {
		return Objects{}, fmt.Errorf("codeMode's NATS is reached over TCP, which a Substrate actor cannot open")
	}
	if ss.Spec.Expose && o.GatewayName == "" {
		return Objects{}, fmt.Errorf("expose serves the service on the shared Gateway, and this operator runs without one")
	}
	tcp, httpPort, daemonPort := corev1.ProtocolTCP, intstr.FromInt32(8080), intstr.FromInt32(sandboxexec.Port)
	noPrivileges := func() *corev1.SecurityContext {
		return &corev1.SecurityContext{AllowPrivilegeEscalation: ptr.To(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}}
	}

	podSecurity, sandboxSecurity := o.sandboxSecurity(native, noPrivileges())

	workingDir, execWorkdir := sandboxWorkdirs(native)
	pod := corev1.PodSpec{
		AutomountServiceAccountToken: ptr.To(false),
		SecurityContext:              podSecurity,
		// The daemon is copied in, so the sandbox's own image needs nothing of it.
		InitContainers: []corev1.Container{{
			Name: "agentidp-exec", Image: o.ExecImage, Args: []string{"install", execBinDir + "/sandbox-exec"},
			VolumeMounts:    []corev1.VolumeMount{{Name: "agentidp-bin", MountPath: execBinDir}},
			SecurityContext: noPrivileges(),
		}},
		Containers: []corev1.Container{{
			Name: ContainerName, Image: ss.Spec.Image, Command: []string{execBinDir + "/sandbox-exec", "serve"}, WorkingDir: workingDir,
			Env: []corev1.EnvVar{{Name: "HOME", Value: Workdir}, {Name: "SANDBOX_EXEC_WORKDIR", Value: execWorkdir},
				{Name: "SANDBOX_EXEC_TOKEN_FILE", Value: execTokenDir + "/" + TokenKey},
				{Name: "SANDBOX_EXEC_MAX_UPLOAD", Value: strconv.Itoa(DefaultMaxUpload)}},
			Ports: []corev1.ContainerPort{{Name: "exec", ContainerPort: sandboxexec.Port}},
			VolumeMounts: []corev1.VolumeMount{{Name: "workspace", MountPath: Workdir}, {Name: "tmp", MountPath: "/tmp"},
				{Name: "agentidp-bin", MountPath: execBinDir, ReadOnly: true}, {Name: "agentidp-token", MountPath: execTokenDir, ReadOnly: true}},
			Resources:       ss.Spec.Resources,
			SecurityContext: sandboxSecurity,
		}},
		Volumes: []corev1.Volume{
			{Name: "workspace", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			{Name: "agentidp-bin", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			{Name: "agentidp-token", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName: TokenSecretName(ss.Name), DefaultMode: ptr.To(int32(0o440))}}},
		},
	}
	pod.RuntimeClassName = o.RuntimeClass(ss.Spec.Runtime)
	if ss.Spec.CodeMode {
		// The trailing dot makes the name absolute: GKE's resolv.conf (ndots:5, six search domains,
		// two answered by the metadata server) made the relay's lookup outlast its dial timeout.
		pod.Containers[0].Env = append(pod.Containers[0].Env, corev1.EnvVar{Name: "SANDBOX_EXEC_NATS_RELAY",
			Value: fmt.Sprintf("%s.%s.svc.cluster.local.:%d", NATSName(ss.Name), ns, NATSPort)})
	}
	podMap, err := toMap(&pod)
	if err != nil {
		return Objects{}, err
	}
	// Only the server reaches a daemon.
	daemonIngress := networkingv1.NetworkPolicyIngressRule{
		From:  []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: serverLabels()}}},
		Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &daemonPort}},
	}
	daemonIngressMap, err := toMap(&daemonIngress)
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
	template.SetLabels(sandboxLabels())
	if err := unstructured.SetNestedMap(template.Object, map[string]any{
		"podTemplate":   map[string]any{"metadata": map[string]any{"labels": map[string]any{LabelSandboxService: ss.Name}}, "spec": podMap},
		"service":       false,
		"networkPolicy": map[string]any{"ingress": []any{daemonIngressMap}, "egress": egressMaps},
	}, "spec"); err != nil {
		return Objects{}, err
	}
	warm := &unstructured.Unstructured{}
	warm.SetGroupVersionKind(sandbox.SandboxWarmPoolGVK)
	warm.SetName(pool)
	warm.SetNamespace(ns)
	warm.SetLabels(sandboxLabels())
	if err := unstructured.SetNestedMap(warm.Object, map[string]any{
		"replicas": int64(0), "sandboxTemplateRef": map[string]any{"name": pool}, "updateStrategy": map[string]any{"type": "Recreate"},
	}, "spec"); err != nil {
		return Objects{}, err
	}

	meta := func() metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: ns, Labels: serverLabels()} }
	sa := &corev1.ServiceAccount{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"}, ObjectMeta: meta()}
	role := &rbacv1.Role{TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "Role"}, ObjectMeta: meta(),
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{sandbox.SandboxClaimGVK.Group}, Resources: []string{"sandboxclaims"}, Verbs: []string{"get", "list", "create", "patch"}},
			{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get", "list"}},
		}}
	role.Rules = append(role.Rules, nativeRules(native)...)
	binding := &rbacv1.RoleBinding{TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "RoleBinding"}, ObjectMeta: meta(),
		RoleRef:  rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: name},
		Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: name, Namespace: ns}}}

	env := []corev1.EnvVar{
		{Name: "SANDBOX_NAMESPACE", Value: ns}, {Name: "SANDBOX_SERVICE", Value: ss.Name}, {Name: "SANDBOX_WARM_POOL", Value: pool},
		{Name: "SANDBOX_FLAVOR", Value: string(ss.Spec.Flavor)},
		{Name: "SANDBOX_TENANT", Value: ss.Spec.TrueForge.TenantName},
		{Name: "SANDBOX_MAX", Value: strconv.Itoa(int(ss.Spec.MaxSandboxes))},
		{Name: "SANDBOX_IDLE_TTL", Value: strconv.Itoa(int(ss.Spec.IdleTTLSeconds))},
		{Name: "SANDBOX_MAX_UPLOAD", Value: strconv.Itoa(DefaultMaxUpload)},
		{Name: "SANDBOX_EXEC_TOKEN_FILE", Value: execTokenDir + "/" + TokenKey},
	}
	env = append(env, nativeEnv(ss)...)
	mounts := []corev1.VolumeMount{{Name: "exec-token", MountPath: execTokenDir, ReadOnly: true}}
	volumes := []corev1.Volume{{Name: "exec-token", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
		SecretName: TokenSecretName(ss.Name)}}}}
	// The server reaches its sandboxes' daemons, and the API server (netpolicy.APIServerEgress,
	// rendered beside).
	serverEgress := []networkingv1.NetworkPolicyEgressRule{{
		To:    []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: sandboxLabels()}}},
		Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &daemonPort}},
	}}
	if o.Substrate != nil {
		var err error
		if env, mounts, volumes, serverEgress, err = substrateServer(ss, o, env, mounts, volumes); err != nil {
			return Objects{}, err
		}
	}
	if a := ss.Spec.Auth; a != nil {
		if a.APIKeySecretRef != "" {
			env = append(env, corev1.EnvVar{Name: "SANDBOX_API_KEYS_DIR", Value: apiKeysDir})
			mounts = append(mounts, corev1.VolumeMount{Name: "api-keys", MountPath: apiKeysDir, ReadOnly: true})
			volumes = append(volumes, corev1.Volume{Name: "api-keys", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName: a.APIKeySecretRef}}})
		}
		if len(a.ServiceAccounts) > 0 {
			subjects := make([]string, 0, len(a.ServiceAccounts))
			for _, s := range a.ServiceAccounts {
				subjects = append(subjects, ServiceAccountSubject(s))
			}
			env = append(env, corev1.EnvVar{Name: "SANDBOX_SERVICE_ACCOUNTS", Value: strings.Join(subjects, ",")})
		}
	}
	dep := &appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"}, ObjectMeta: meta(),
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: serverLabels()},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: serverLabels()},
				Spec: corev1.PodSpec{
					ServiceAccountName: name,
					SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: ptr.To(true),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
					Containers: []corev1.Container{{
						Name: "server", Image: o.ServerImage, Env: env, VolumeMounts: mounts,
						Ports:          []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
						ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: httpPort}}},
						SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: ptr.To(false), ReadOnlyRootFilesystem: ptr.To(true),
							Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("20m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
						},
					}},
					Volumes: volumes,
				},
			},
		},
	}
	svc := &corev1.Service{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"}, ObjectMeta: meta(),
		Spec: corev1.ServiceSpec{Selector: serverLabels(), Ports: []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: httpPort}}}}

	from := make([]networkingv1.NetworkPolicyPeer, 0, len(ss.Spec.Callers)+1)
	for _, c := range ss.Spec.Callers {
		from = append(from, networkingv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{"kubernetes.io/metadata.name": c}}})
	}
	if ss.Spec.Expose {
		from = append(from, o.gatewayPeer())
	}
	serverNP := &networkingv1.NetworkPolicy{
		TypeMeta: metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"}, ObjectMeta: meta(),
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: serverLabels()},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{{From: from, Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &httpPort}}}},
			Egress:      serverEgress,
		},
	}
	sandboxesNP := &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{Name: pool, Namespace: ns, Labels: sandboxLabels()},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: sandboxLabels()},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{daemonIngress},
			Egress:      egress,
		},
	}
	objs := Objects{Template: template, WarmPool: warm, ServiceAccount: sa, Role: role, RoleBinding: binding, Deployment: dep,
		Service: svc, ServerNetworkPolicy: serverNP, SandboxesNetworkPolicy: sandboxesNP}
	if o.Substrate != nil {
		objs.Template, objs.WarmPool, objs.SandboxesNetworkPolicy = nil, nil, nil
	}
	if o.External != nil {
		if err := externalize(ss, o.External, &objs, sandboxLabels()); err != nil {
			return Objects{}, err
		}
	}
	if ss.Spec.CodeMode {
		objs.NATS = buildNATS(ss, o, natsLabels, sandboxLabels, natsPort, natsWSPort)
	}
	if ss.Spec.Expose {
		route, err := buildRoute(ss, o)
		if err != nil {
			return Objects{}, err
		}
		objs.Route = route
	}
	return objs, nil
}

// buildRoute is an exposed service's HTTPRoute on the shared Gateway: RoutePath, rewritten to "/",
// to the server's Service. The server authenticates its callers itself (auth is required).
func buildRoute(ss *platformv1beta1.SandboxService, o Options) (*unstructured.Unstructured, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gateway.HTTPRouteGVK)
	u.SetNamespace(ss.Namespace)
	u.SetName(ServerName(ss.Name))
	u.SetLabels(map[string]string{LabelServer: ss.Name})
	err := unstructured.SetNestedMap(u.Object, map[string]any{
		"parentRefs": []any{map[string]any{"group": "gateway.networking.k8s.io", "kind": "Gateway", "name": o.GatewayName,
			"namespace": o.GatewayNamespace}},
		"rules": []any{map[string]any{
			"matches": []any{map[string]any{"path": map[string]any{"type": "PathPrefix", "value": RoutePath(ss.Namespace, ss.Name) + "/"}}},
			"filters": []any{map[string]any{"type": "URLRewrite", "urlRewrite": map[string]any{
				"path": map[string]any{"type": "ReplacePrefixMatch", "replacePrefixMatch": "/"}}}},
			"backendRefs": []any{map[string]any{"name": ServerName(ss.Name), "port": int64(80)}},
			// A command may run for the whole of its timeout (an hour at most).
			"timeouts": map[string]any{"request": "3700s"},
		}},
	}, "spec")
	return u, err
}

// buildNATS is a codeMode service's NATS: its own server, since a service serves one TrueForge
// tenant; the sandboxes reach its plain port, the callers' namespaces its WebSocket.
func buildNATS(ss *platformv1beta1.SandboxService, o Options, natsLabels, sandboxLabels func() map[string]string,
	natsPort, natsWSPort intstr.IntOrString) *NATSObjects {
	name, ns, tcp := NATSName(ss.Name), ss.Namespace, corev1.ProtocolTCP
	meta := func() metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: ns, Labels: natsLabels()} }
	password := func(key string) *corev1.EnvVarSource {
		return &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: NATSSecretName(ss.Name)}, Key: key}}
	}
	cm := &corev1.ConfigMap{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}, ObjectMeta: meta(),
		Data: map[string]string{"nats.conf": natsConfig}}
	dep := &appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"}, ObjectMeta: meta(),
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: natsLabels()},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: natsLabels()},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: ptr.To(false),
					SecurityContext: o.ids(&corev1.PodSecurityContext{RunAsNonRoot: ptr.To(true),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}}, false),
					Containers: []corev1.Container{{
						Name: "nats", Image: o.NATSImage, Args: []string{"-c", "/etc/nats/nats.conf"},
						Env: []corev1.EnvVar{{Name: "TRUEFORGE_PASSWORD", ValueFrom: password(NATSPasswordKeys[0])},
							{Name: "SANDBOX_PASSWORD", ValueFrom: password(NATSPasswordKeys[1])}},
						Ports: []corev1.ContainerPort{{Name: "client", ContainerPort: NATSPort}, {Name: "websocket", ContainerPort: NATSWebSocketPort}},
						ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
							Path: "/healthz", Port: intstr.FromInt32(8222)}}},
						VolumeMounts: []corev1.VolumeMount{{Name: "config", MountPath: "/etc/nats", ReadOnly: true}},
						SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: ptr.To(false), ReadOnlyRootFilesystem: ptr.To(true),
							Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
						},
					}},
					Volumes: []corev1.Volume{{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: name}}}}},
				},
			},
		},
	}
	svc := &corev1.Service{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"}, ObjectMeta: meta(),
		Spec: corev1.ServiceSpec{Selector: natsLabels(), Ports: []corev1.ServicePort{
			{Name: "client", Port: NATSPort, TargetPort: natsPort}, {Name: "websocket", Port: NATSWebSocketPort, TargetPort: natsWSPort}}}}
	callers := make([]networkingv1.NetworkPolicyPeer, 0, len(ss.Spec.Callers))
	for _, c := range ss.Spec.Callers {
		callers = append(callers, networkingv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{"kubernetes.io/metadata.name": c}}})
	}
	np := &networkingv1.NetworkPolicy{
		TypeMeta: metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"}, ObjectMeta: meta(),
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: natsLabels()},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{
				{From: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: sandboxLabels()}}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &natsPort}}},
				{From: callers, Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &natsWSPort}}},
			},
			Egress: []networkingv1.NetworkPolicyEgressRule{}, // NATS calls no one
		},
	}
	return &NATSObjects{Config: cm, Deployment: dep, Service: svc, NetworkPolicy: np}
}

// relayPeer is the relay's pods in ns: the relay Deployment's, or the operator's when it serves the
// relay in process.
func relayPeer(ns string) networkingv1.NetworkPolicyPeer {
	return networkingv1.NetworkPolicyPeer{
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": ns}},
		PodSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: "control-plane", Operator: metav1.LabelSelectorOpIn, Values: []string{"controller-manager", "substrate-relay"}}}}}
}
