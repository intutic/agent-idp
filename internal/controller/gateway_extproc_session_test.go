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
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"time"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/gatewayextproc"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/sessionrouter"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

var _ = Describe("GatewayExtProcSessionBroker", func() {
	var b *GatewayExtProcSessionBroker

	BeforeEach(func() {
		b = &GatewayExtProcSessionBroker{Client: k8sClient}
	})

	It("mints a new AgentSession owned by the ManagedAgent, on first-seen contextId", func() {
		ma := newTestManagedAgent("session-mint-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		name, err := b.EnsureSession(ctx, ma.Namespace, ma.Name, "conv-abc", gatewayextproc.Caller{})
		Expect(err).NotTo(HaveOccurred())
		Expect(name).NotTo(BeEmpty())

		session := &platformv1beta1.AgentSession{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ma.Namespace, Name: name}, session)).To(Succeed())
		Expect(session.Spec.AgentRef).To(Equal(ma.Name))
		Expect(session.Spec.ContextID).To(Equal("conv-abc"))
		Expect(session.Labels).To(HaveKeyWithValue("platform.agentidp.io/agent", ma.Name))

		owners := session.GetOwnerReferences()
		Expect(owners).To(HaveLen(1))
		Expect(owners[0].Name).To(Equal(ma.Name))
		Expect(owners[0].Kind).To(Equal("ManagedAgent"))
	})

	It("returns the same session name on a second call with the same contextId (idempotent)", func() {
		ma := newTestManagedAgent("session-idempotent-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		first, err := b.EnsureSession(ctx, ma.Namespace, ma.Name, "conv-same", gatewayextproc.Caller{})
		Expect(err).NotTo(HaveOccurred())
		second, err := b.EnsureSession(ctx, ma.Namespace, ma.Name, "conv-same", gatewayextproc.Caller{})
		Expect(err).NotTo(HaveOccurred())
		Expect(second).To(Equal(first))

		list := &platformv1beta1.AgentSessionList{}
		Expect(k8sClient.List(ctx, list, client.InNamespace(ma.Namespace))).To(Succeed())
		count := 0
		for _, s := range list.Items {
			if s.Spec.AgentRef == ma.Name && s.Spec.ContextID == "conv-same" {
				count++
			}
		}
		Expect(count).To(Equal(1))
	})

	It("mints distinct sessions for distinct contextIds on the same agent", func() {
		ma := newTestManagedAgent("session-distinct-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		nameA, err := b.EnsureSession(ctx, ma.Namespace, ma.Name, "conv-a", gatewayextproc.Caller{})
		Expect(err).NotTo(HaveOccurred())
		nameB, err := b.EnsureSession(ctx, ma.Namespace, ma.Name, "conv-b", gatewayextproc.Caller{})
		Expect(err).NotTo(HaveOccurred())
		Expect(nameA).NotTo(Equal(nameB))
	})

	It("errors when the ManagedAgent doesn't exist", func() {
		_, err := b.EnsureSession(ctx, testDefaultNamespace, "does-not-exist-"+randSuffix(), "conv-x", gatewayextproc.Caller{})
		Expect(err).To(HaveOccurred())
	})

	It("records the caller that opened a conversation and refuses it to anyone else, on sends and task calls", func() {
		alice := gatewayextproc.Caller{Issuer: "https://kubernetes.default.svc.cluster.local", Subject: "system:serviceaccount:team:alice"}
		bob := gatewayextproc.Caller{Issuer: alice.Issuer, Subject: "system:serviceaccount:team:bob"}
		ma := newTestManagedAgent("session-owned-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		name, err := b.EnsureSession(ctx, ma.Namespace, ma.Name, "conv-owned", alice)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, &platformv1beta1.AgentSession{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ma.Namespace}})
		})
		live := &platformv1beta1.AgentSession{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ma.Namespace, Name: name}, live)).To(Succeed())
		Expect(live.Spec.Caller).To(Equal(&platformv1beta1.AgentSessionCaller{Issuer: alice.Issuer, Subject: alice.Subject}))

		again, err := b.EnsureSession(ctx, ma.Namespace, ma.Name, "conv-owned", alice)
		Expect(err).NotTo(HaveOccurred())
		Expect(again).To(Equal(name))
		_, err = b.EnsureSession(ctx, ma.Namespace, ma.Name, "conv-owned", bob)
		Expect(err).To(MatchError(gatewayextproc.ErrOtherCaller))
		Expect(b.CheckCaller(ctx, ma.Namespace, name, bob)).To(MatchError(gatewayextproc.ErrOtherCaller))
		Expect(b.CheckCaller(ctx, ma.Namespace, name, alice)).To(Succeed())
		Expect(b.CheckCaller(ctx, ma.Namespace, "no-such-session", bob)).To(Succeed(), "the router answers for a session that does not exist")

		By("the caller is fixed once set (CEL)")
		live.Spec.Caller = &platformv1beta1.AgentSessionCaller{Issuer: bob.Issuer, Subject: bob.Subject}
		Expect(k8sClient.Update(ctx, live)).To(MatchError(ContainSubstring("caller is immutable")))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ma.Namespace, Name: name}, live)).To(Succeed())
		live.Spec.Caller = nil
		Expect(k8sClient.Update(ctx, live)).To(MatchError(ContainSubstring("caller is set when the session is minted and never changes")))

		By("a session opened without a caller is anyone's")
		open, err := b.EnsureSession(ctx, ma.Namespace, ma.Name, "conv-open", gatewayextproc.Caller{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, &platformv1beta1.AgentSession{ObjectMeta: metav1.ObjectMeta{Name: open, Namespace: ma.Namespace}})
		})
		_, err = b.EnsureSession(ctx, ma.Namespace, ma.Name, "conv-open", bob)
		Expect(err).NotTo(HaveOccurred())
	})
})

var _ = Describe("GatewayExtProcSessionActivityRecorder", func() {
	It("stamps last-activity on the session, throttles repeat stamps, and stamps again once the window has passed", func() {
		ns := "act-" + randSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		session := &platformv1beta1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "talker-session-1", Namespace: ns},
			Spec:       platformv1beta1.AgentSessionSpec{AgentRef: "talker", ContextID: "ctx-1"},
		}
		Expect(k8sClient.Create(ctx, session)).To(Succeed())

		// A fake clock ahead of the API server's creationTimestamp, so the anchor can only come
		// from the stamp (RFC 3339 carries whole seconds, hence the truncation).
		now := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
		r := &GatewayExtProcSessionActivityRecorder{Client: k8sClient, Now: func() time.Time { return now }}
		r.Touch(ctx, ns, session.Name)

		live := &platformv1beta1.AgentSession{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(session), live)).To(Succeed())
		Expect(live.Annotations).To(HaveKeyWithValue(platformv1beta1.AnnotationLastActivity, now.Format(time.RFC3339)))
		Expect(sessionLastActivity(live)).To(HaveValue(Equal(now)))
		Expect(sessionTTLAnchor(live)).To(Equal(now), "the anchor follows the stamp, not the creation time")
		rv := live.ResourceVersion

		By("a second turn thirty seconds later is throttled: no write")
		now = now.Add(30 * time.Second)
		r.Touch(ctx, ns, session.Name)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(session), live)).To(Succeed())
		Expect(live.ResourceVersion).To(Equal(rv))

		By("a turn after the throttle window stamps again")
		now = now.Add(activityStampThrottle)
		r.Touch(ctx, ns, session.Name)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(session), live)).To(Succeed())
		Expect(live.Annotations[platformv1beta1.AnnotationLastActivity]).To(Equal(now.Format(time.RFC3339)))

		By("a metered call newer than the stamp wins, and a malformed stamp is ignored")
		later := metav1.NewTime(now.Add(time.Minute))
		live.Status.Usage.LastEventTime = &later
		Expect(sessionLastActivity(live)).To(HaveValue(Equal(later.Time)))
		live.Annotations[platformv1beta1.AnnotationLastActivity] = "not-a-time"
		Expect(sessionLastActivity(live)).To(HaveValue(Equal(later.Time)))
	})
})

var _ = Describe("GatewayExtProcSessionEndpointResolver", func() {
	It("hands the router a kagent 1.0 session's own LiteLLM key as the bearer", func() {
		ns := "res-" + randSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		session := &platformv1beta1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "planner-session-1", Namespace: ns},
			Spec:       platformv1beta1.AgentSessionSpec{AgentRef: "planner", ContextID: "ctx-1"},
		}
		Expect(k8sClient.Create(ctx, session)).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "planner-session-1-litellm-key", Namespace: ns},
			StringData: map[string]string{"api-key": "sk-session-key"},
		})).To(Succeed())
		session.Status.KagentInstanceID = "inst-1"
		session.Status.Endpoint = "grpc://kagent-controller.kagent.svc.cluster.local:8083"
		session.Status.LiteLLMKeySecretRef = "planner-session-1-litellm-key"
		Expect(k8sClient.Status().Update(ctx, session)).To(Succeed())

		r := &GatewayExtProcSessionEndpointResolver{Client: k8sClient}
		target, err := r.Resolve(ctx, ns, session.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(target.Kind).To(Equal(sessionrouter.TargetA2AGRPC))
		Expect(target.BearerToken).To(Equal("sk-session-key"))
		Expect(target.Agent).To(Equal("planner"), "the router refuses a request for another agent's session")
		Expect(target.ContextID).To(Equal("ctx-1"), "the bridge restores the conversation's contextId on replies")

		session.Status.LiteLLMKeySecretRef = ""
		Expect(k8sClient.Status().Update(ctx, session)).To(Succeed())
		target, err = r.Resolve(ctx, ns, session.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(target.BearerToken).To(BeEmpty())
	})
})

var _ = Describe("GatewayExtProcSessionEndpointResolver A2A upstreams", func() {
	It("resolves a kagent 0.10 agent to its own Service, speaking A2A 0.3, and a missing agent to none", func() {
		ma := newTestManagedAgent("upstream-v010-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		r := &GatewayExtProcSessionEndpointResolver{Client: k8sClient, Kagent: kagent.V1alpha2}
		target, err := r.ResolveAgent(ctx, ma.Namespace, ma.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(target.Agent).To(Equal(ma.Name))
		Expect(target.Endpoint).To(Equal("http://" + ma.Name + "." + ma.Namespace + ".svc.cluster.local:8080/"))
		Expect(target.Versions).To(Equal([]string{"0.3"}))

		target, err = r.ResolveAgent(ctx, ma.Namespace, "nobody-"+randSuffix())
		Expect(err).NotTo(HaveOccurred())
		Expect(target.Agent).To(BeEmpty())
	})

	It("gives a per-session sandbox the A2A versions its agent's class declares", func() {
		class := &platformv1beta1.HarnessClass{
			ObjectMeta: metav1.ObjectMeta{Name: "legacy-" + randSuffix()},
			Spec: platformv1beta1.HarnessClassSpec{
				Image:        platformv1beta1.HarnessClassImage{Repository: "ghcr.io/x/legacy", Tag: "1"},
				Capabilities: platformv1beta1.HarnessClassCapabilities{A2AVersions: []string{"0.3"}},
			},
		}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
		ma := newTestManagedAgent("upstream-session-" + randSuffix())
		ma.Spec.Harness.Type = class.Name
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), Scope: platformv1beta1.SandboxScopeSession}
		Expect(k8sClient.Update(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		session := &platformv1beta1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: ma.Name + "-session-1", Namespace: ma.Namespace},
			Spec:       platformv1beta1.AgentSessionSpec{AgentRef: ma.Name, ContextID: "ctx-legacy"},
		}
		Expect(k8sClient.Create(ctx, session)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, session) })
		session.Status.Endpoint = "http://legacy-session-1.default.svc.cluster.local:8080"
		Expect(k8sClient.Status().Update(ctx, session)).To(Succeed())

		r := &GatewayExtProcSessionEndpointResolver{Client: k8sClient, Kagent: kagent.V1alpha3}
		target, err := r.Resolve(ctx, ma.Namespace, session.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(target.Versions).To(Equal([]string{"0.3"}))
		Expect(target.Endpoint).To(Equal(session.Status.Endpoint))
	})
})
