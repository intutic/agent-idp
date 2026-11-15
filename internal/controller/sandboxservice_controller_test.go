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

package controller

import (
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/gateway"
	"github.com/intutic/agent-idp/pkg/metering"
	"github.com/intutic/agent-idp/pkg/netpolicy"
	"github.com/intutic/agent-idp/pkg/sandbox"
	"github.com/intutic/agent-idp/pkg/sandboxserver"
)

var _ = Describe("SandboxServiceReconciler", func() {
	var (
		ns string
		r  *SandboxServiceReconciler
		ss *platformv1beta1.SandboxService
	)
	reconcileOnce := func() {
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ss)})
		Expect(err).NotTo(HaveOccurred())
	}
	live := func() *platformv1beta1.SandboxService {
		out := &platformv1beta1.SandboxService{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), out)).To(Succeed())
		return out
	}
	ready := func() *metav1.Condition {
		for _, c := range live().Status.Conditions {
			if c.Type == "Ready" {
				return &c
			}
		}
		return nil
	}
	get := func(obj client.Object, name string) {
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, obj)).To(Succeed())
	}

	BeforeEach(func() {
		ns = "sandboxes-" + randSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		r = &SandboxServiceReconciler{Client: k8sClient, Applier: NewApplier(k8sClient, k8sClient.Scheme()), Image: "ghcr.io/intutic/sandbox-server:test",
			ExecImage: "ghcr.io/intutic/sandbox-exec:test", GatewayName: "agentidp-gateway", GatewayNamespace: "agentidp-system",
			APIServerEgress: netpolicy.APIServerEgress{Mode: "cidr", CIDRs: []string{"172.18.0.2/32"}, Port: 6443}}
		ss = &platformv1beta1.SandboxService{
			ObjectMeta: metav1.ObjectMeta{Name: "tf", Namespace: ns},
			Spec: platformv1beta1.SandboxServiceSpec{
				Flavor: platformv1beta1.SandboxServiceFlavorTrueForge, TrueForge: platformv1beta1.SandboxServiceTrueForge{TenantName: "acme"},
				Callers: []string{"trueforge"}, EgressCIDRs: []string{"10.20.0.0/16"}, TenantRef: "acme-co",
			},
		}
		Expect(k8sClient.Create(ctx, ss)).To(Succeed())
	})

	It("takes its defaults from the API", func() {
		got := live().Spec
		Expect(got.Image).To(Equal("python:3.12-slim-bookworm"))
		Expect(got.Runtime).To(Equal("gvisor"))
		Expect(got.MaxSandboxes).To(Equal(int32(20)))
		Expect(got.IdleTTLSeconds).To(Equal(int32(1800)))
	})

	It("runs Code Mode's NATS with codeMode: its users' passwords minted, the sandboxes relaying to it, and none of it without codeMode", func() {
		r.NATSImage = "nats:test"
		ss.Spec.CodeMode = true
		Expect(k8sClient.Update(ctx, ss)).To(Succeed())
		reconcileOnce()

		users := &corev1.Secret{}
		get(users, "tf-nats-users")
		for _, k := range sandboxserver.NATSPasswordKeys {
			Expect(users.Data[k]).To(HaveLen(32), k)
		}
		dep := &appsv1.Deployment{}
		get(dep, "tf-nats")
		Expect(dep.Spec.Template.Spec.Containers[0].Image).To(Equal("nats:test"))
		cm := &corev1.ConfigMap{}
		get(cm, "tf-nats")
		Expect(cm.Data["nats.conf"]).To(ContainSubstring("no_auth_user: sandbox"))
		np := &networkingv1.NetworkPolicy{}
		get(np, "tf-nats")
		Expect(np.Spec.Ingress[0].Ports[0].Port.IntValue()).To(Equal(sandboxserver.NATSPort))
		Expect(np.Spec.Ingress[0].From[0].PodSelector.MatchLabels).To(HaveKeyWithValue(sandboxserver.LabelSandboxService, "tf"))
		Expect(np.Spec.Ingress[1].Ports[0].Port.IntValue()).To(Equal(sandboxserver.NATSWebSocketPort))
		Expect(np.Spec.Ingress[1].From[0].NamespaceSelector.MatchLabels).To(HaveKeyWithValue("kubernetes.io/metadata.name", "trueforge"))

		tmpl := &unstructured.Unstructured{}
		tmpl.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
		get(tmpl, "tf-sandboxes")
		containers, _, _ := unstructured.NestedSlice(tmpl.Object, "spec", "podTemplate", "spec", "containers")
		Expect(containers[0].(map[string]any)["env"]).To(ContainElement(HaveKeyWithValue("name", "SANDBOX_EXEC_NATS_RELAY")))
		sandboxes := &networkingv1.NetworkPolicy{}
		get(sandboxes, "tf-sandboxes")
		last := sandboxes.Spec.Egress[len(sandboxes.Spec.Egress)-1]
		Expect(last.To[0].PodSelector.MatchLabels).To(HaveKeyWithValue(sandboxserver.LabelNATS, "tf"))

		By("codeMode off removes the NATS")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), ss)).To(Succeed())
		ss.Spec.CodeMode = false
		Expect(k8sClient.Update(ctx, ss)).To(Succeed())
		reconcileOnce()
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "tf-nats"}, &appsv1.Deployment{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "tf-nats-users"}, &corev1.Secret{}))).To(BeTrue())
	})

	It("refuses a tenant name a sandbox id could not carry", func() {
		bad := ss.DeepCopy()
		bad.ObjectMeta = metav1.ObjectMeta{Name: "bad", Namespace: ns}
		bad.Spec.TrueForge.TenantName = "a.b"
		Expect(k8sClient.Create(ctx, bad)).NotTo(Succeed())
	})

	It("renders the sandboxes and the server, and serves once the server is available", func() {
		reconcileOnce()
		Expect(ready().Reason).To(Equal(reasonSandboxServiceStarting), ready().Message)
		Expect(live().Status.URL).To(BeEmpty())

		tmpl := &unstructured.Unstructured{}
		tmpl.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
		get(tmpl, "tf-sandboxes")
		pod, _, _ := unstructured.NestedMap(tmpl.Object, "spec", "podTemplate", "spec")
		Expect(pod["runtimeClassName"]).To(Equal("gvisor"))
		Expect(pod["automountServiceAccountToken"]).To(BeFalse())
		c := pod["containers"].([]any)[0].(map[string]any)
		Expect(c["name"]).To(Equal(sandboxserver.ContainerName))
		Expect(c["image"]).To(Equal("python:3.12-slim-bookworm"))
		Expect(c["workingDir"]).To(Equal(sandboxserver.Workdir))
		Expect(c["command"]).To(Equal([]any{"/opt/agentidp/sandbox-exec", "serve"}), "the daemon is the sandbox's process")
		initc := pod["initContainers"].([]any)[0].(map[string]any)
		Expect(initc["image"]).To(Equal("ghcr.io/intutic/sandbox-exec:test"))
		Expect(initc["args"]).To(Equal([]any{"install", "/opt/agentidp/sandbox-exec"}))
		labels, _, _ := unstructured.NestedStringMap(tmpl.Object, "spec", "podTemplate", "metadata", "labels")
		Expect(labels).To(HaveKeyWithValue(sandboxserver.LabelSandboxService, "tf"))
		ingress, _, _ := unstructured.NestedSlice(tmpl.Object, "spec", "networkPolicy", "ingress")
		Expect(ingress).To(HaveLen(1), "only the server reaches the daemon")

		pool := &unstructured.Unstructured{}
		pool.SetGroupVersionKind(sandbox.SandboxWarmPoolGVK)
		get(pool, "tf-sandboxes")
		Expect(pool.Object["spec"].(map[string]any)["replicas"]).To(BeEquivalentTo(0))

		sandboxes := &networkingv1.NetworkPolicy{}
		get(sandboxes, "tf-sandboxes")
		Expect(sandboxes.Spec.Ingress).To(HaveLen(1))
		Expect(sandboxes.Spec.Ingress[0].From[0].PodSelector.MatchLabels).To(HaveKeyWithValue(sandboxserver.LabelServer, "tf"))
		Expect(sandboxes.Spec.Ingress[0].Ports[0].Port.IntValue()).To(Equal(9000))
		Expect(sandboxes.Spec.Egress).To(HaveLen(2), "DNS and the listed networks")
		Expect(sandboxes.Spec.Egress[1].To[0].IPBlock.CIDR).To(Equal("10.20.0.0/16"))

		server := &networkingv1.NetworkPolicy{}
		get(server, "tf-sandbox-server")
		// The applier stamps its managed label on the objects: none may leak into a selector, which
		// would then select no pod (found live: the server could not reach its sandboxes).
		for _, sel := range []map[string]string{sandboxes.Spec.PodSelector.MatchLabels, sandboxes.Spec.Ingress[0].From[0].PodSelector.MatchLabels,
			server.Spec.PodSelector.MatchLabels, server.Spec.Egress[0].To[0].PodSelector.MatchLabels} {
			Expect(sel).NotTo(HaveKey(platformv1beta1.LabelManaged))
		}
		Expect(server.Spec.Ingress[0].From[0].NamespaceSelector.MatchLabels).To(HaveKeyWithValue("kubernetes.io/metadata.name", "trueforge"))
		Expect(server.Spec.Ingress[0].From).To(HaveLen(1), "not exposed: no Gateway ingress")
		Expect(server.Spec.Egress).To(HaveLen(1), "the sandboxes' daemons")
		Expect(server.Spec.Egress[0].Ports[0].Port.IntValue()).To(Equal(9000))
		token := &corev1.Secret{}
		get(token, "tf-sandbox-token")
		Expect(token.Data[sandboxserver.TokenKey]).To(HaveLen(43), "a minted 32-byte token")
		Expect(token.OwnerReferences).To(HaveLen(1))
		get(&networkingv1.NetworkPolicy{}, "tf-sandbox-server-apiserver")

		role := &rbacv1.Role{}
		get(role, "tf-sandbox-server")
		Expect(role.Rules).NotTo(ContainElement(HaveField("Resources", ContainElement("pods/exec"))), "commands go to the daemon, not through pods/exec")
		get(&corev1.Service{}, "tf-sandbox-server")

		dep := &appsv1.Deployment{}
		get(dep, "tf-sandbox-server")
		env := map[string]string{}
		for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
			env[e.Name] = e.Value
		}
		Expect(env).To(HaveKeyWithValue("SANDBOX_TENANT", "acme"))
		Expect(env).To(HaveKeyWithValue("SANDBOX_WARM_POOL", "tf-sandboxes"))
		Expect(env).To(HaveKeyWithValue("SANDBOX_MAX", "20"))
		Expect(env).To(HaveKeyWithValue("SANDBOX_IDLE_TTL", "1800"))

		dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		reconcileOnce()
		Expect(ready().Status).To(Equal(metav1.ConditionTrue))
		Expect(live().Status.URL).To(Equal("http://tf-sandbox-server." + ns + ".svc.cluster.local"))
	})

	It("runs its sandboxes under an agent-sandbox class's RuntimeClass, with egress networks allowed", func() {
		class := &platformv1beta1.SandboxClass{ObjectMeta: metav1.ObjectMeta{Name: "as-" + randSuffix()}, Spec: platformv1beta1.SandboxClassSpec{
			Provider: platformv1beta1.SandboxProviderAgentSandbox, AgentSandbox: &platformv1beta1.SandboxClassAgentSandbox{RuntimeClassName: "kata-qemu"}}}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
		svc := ss.DeepCopy()
		svc.ObjectMeta = metav1.ObjectMeta{Name: "onclass", Namespace: ns}
		svc.Spec.ClassName = class.Name
		Expect(k8sClient.Create(ctx, svc)).To(Succeed(), "egressCIDRs and an undigested image are fine on an agent-sandbox class")
		ss = svc

		By("not Ready yet: the class has not been checked")
		reconcileOnce()
		Expect(ready().Reason).To(Equal("SandboxClassNotReady"))

		class.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "BackendInstalled",
			ObservedGeneration: class.Generation, LastTransitionTime: metav1.Now()}}
		Expect(k8sClient.Status().Update(ctx, class)).To(Succeed())
		reconcileOnce()
		tmpl := &unstructured.Unstructured{}
		tmpl.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
		get(tmpl, "onclass-sandboxes")
		pod, _, _ := unstructured.NestedMap(tmpl.Object, "spec", "podTemplate", "spec")
		Expect(pod["runtimeClassName"]).To(Equal("kata-qemu"), "the class's RuntimeClass, not spec.runtime's gvisor")
	})

	It("serves the Native flavor only with auth and its own block, and runs Root only on a sandboxed runtime", func() {
		native := func(name string) *platformv1beta1.SandboxService {
			return &platformv1beta1.SandboxService{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
				Spec: platformv1beta1.SandboxServiceSpec{Flavor: platformv1beta1.SandboxServiceFlavorNative, Callers: []string{ns},
					Native: &platformv1beta1.SandboxServiceNative{Images: []string{"docker.io/alexgshaw/"}},
					Auth:   &platformv1beta1.SandboxServiceAuth{ServiceAccounts: []platformv1beta1.SandboxServiceAccount{{Namespace: ns, Name: "harbor"}}}}}
		}
		noAuth := native("noauth")
		noAuth.Spec.Auth = nil
		Expect(k8sClient.Create(ctx, noAuth)).To(MatchError(ContainSubstring("the Native flavor needs auth")))
		both := native("both")
		both.Spec.TrueForge = platformv1beta1.SandboxServiceTrueForge{TenantName: "acme"}
		Expect(k8sClient.Create(ctx, both)).To(MatchError(ContainSubstring("set exactly the block matching flavor")))
		tf := native("tf-without-block")
		tf.Spec.Flavor, tf.Spec.Native = platformv1beta1.SandboxServiceFlavorTrueForge, nil
		Expect(k8sClient.Create(ctx, tf)).To(MatchError(ContainSubstring("set exactly the block matching flavor")))

		root := native("root")
		root.Spec.Native.User = platformv1beta1.SandboxUserRoot
		root.Spec.Runtime = "runc"
		Expect(k8sClient.Create(ctx, root)).To(Succeed())
		ss = root
		reconcileOnce()
		Expect(ready().Reason).To(Equal(reasonSandboxServiceInvalid))
		Expect(ready().Message).To(ContainSubstring("runc shares the host kernel"))

		ok := native("ok")
		ok.Spec.Native.User = platformv1beta1.SandboxUserRoot
		Expect(k8sClient.Create(ctx, ok)).To(Succeed(), "Root on the default gVisor runtime")
		ss = ok
		reconcileOnce()
		Expect(ready().Reason).To(Equal(reasonSandboxServiceStarting), ready().Message)
	})

	It("refuses an egress network that is not a CIDR", func() {
		ss.Spec.EgressCIDRs = []string{"example.com"}
		Expect(k8sClient.Update(ctx, ss)).To(Succeed())
		reconcileOnce()
		Expect(ready().Reason).To(Equal(reasonSandboxServiceInvalid))
	})

	It("counts its sandboxes and bills each Ready one's seconds to its tenant", func() {
		claim := func(name string, isReady bool) {
			u, err := sandbox.BuildNamedClaim(ns, name, "tf-sandboxes", map[string]string{sandboxserver.LabelSandboxService: "tf"})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Create(ctx, u)).To(Succeed())
			if isReady {
				Expect(unstructured.SetNestedSlice(u.Object, []any{map[string]any{"type": "Ready", "status": "True", "reason": "Ready",
					"message": "", "lastTransitionTime": time.Now().UTC().Format(time.RFC3339)}}, "status", "conditions")).To(Succeed())
				Expect(k8sClient.Status().Update(ctx, u)).To(Succeed())
			}
		}
		claim("sbx-1", true)
		claim("sbx-2", false)
		reconcileOnce()
		Expect(live().Status.ActiveSandboxes).To(Equal(int32(2)))

		sink := &recordingInserter{}
		clock := time.Date(2026, 10, 24, 18, 30, 12, 0, time.UTC)
		_, err := (&SandboxMeter{Client: k8sClient, Store: sink, Now: func() time.Time { return clock }}).EmitOnce(ctx)
		Expect(err).NotTo(HaveOccurred())
		var mine []metering.UsageEvent
		for _, e := range sink.events {
			if e.Agent == SandboxServiceMeterAgent(ns, "tf") {
				mine = append(mine, e)
			}
		}
		Expect(mine).To(HaveLen(1), "the Ready sandbox, not the one still starting")
		Expect(mine[0].Session).To(Equal("sbx-1"))
		Expect(mine[0].Tenant).To(Equal("acme-co"))
		Expect(mine[0].Meter).To(Equal(metering.MeterSandboxSeconds))
		Expect(mine[0].Value).To(Equal(60.0))
	})

	It("requires auth to be exposed, and serves an exposed service on the Gateway", func() {
		ss.Spec.Expose = true
		Expect(k8sClient.Update(ctx, ss)).NotTo(Succeed(), "exposed without auth")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), ss)).To(Succeed())
		ss.Spec.Expose = true
		ss.Spec.Auth = &platformv1beta1.SandboxServiceAuth{APIKeySecretRef: "tf-keys",
			ServiceAccounts: []platformv1beta1.SandboxServiceAccount{{Namespace: "trueforge", Name: "forge"}}}
		Expect(k8sClient.Update(ctx, ss)).To(Succeed())
		reconcileOnce()

		route := &unstructured.Unstructured{}
		route.SetGroupVersionKind(gateway.HTTPRouteGVK)
		get(route, "tf-sandbox-server")
		match, _, _ := unstructured.NestedSlice(route.Object, "spec", "rules")
		Expect(fmt.Sprint(match)).To(ContainSubstring("/sandbox/" + ns + "/tf/"))
		server := &networkingv1.NetworkPolicy{}
		get(server, "tf-sandbox-server")
		Expect(server.Spec.Ingress[0].From).To(HaveLen(2), "the callers and the Gateway")

		dep := &appsv1.Deployment{}
		get(dep, "tf-sandbox-server")
		env := map[string]string{}
		for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
			env[e.Name] = e.Value
		}
		Expect(env).To(HaveKeyWithValue("SANDBOX_SERVICE_ACCOUNTS", "system:serviceaccount:trueforge:forge"))
		Expect(env).To(HaveKey("SANDBOX_API_KEYS_DIR"))
		dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		reconcileOnce()
		Expect(live().Status.ExternalURL).To(Equal("http://agentidp-gateway.agentidp-system.svc.cluster.local/sandbox/" + ns + "/tf/"))

		By("an unexposed service loses its route")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), ss)).To(Succeed())
		ss.Spec.Expose = false
		Expect(k8sClient.Update(ctx, ss)).To(Succeed())
		reconcileOnce()
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "tf-sandbox-server"}, route)).NotTo(Succeed())
		Expect(live().Status.ExternalURL).To(BeEmpty())
	})

	It("says so when the operator runs without a server image", func() {
		r.Image = ""
		reconcileOnce()
		Expect(ready().Reason).To(Equal(reasonSandboxServiceNotConfigured))
	})
})
