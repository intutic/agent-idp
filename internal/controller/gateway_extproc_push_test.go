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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/sessionrouter"
)

var _ = Describe("GatewayExtProcPushStore", func() {
	It("keeps a task's callbacks in a Secret its conversation owns, lists the task on it, and forgets both once the task is done", func() {
		ns := "push-" + randSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		session := &platformv1beta1.AgentSession{ObjectMeta: metav1.ObjectMeta{Name: "helper-session-1", Namespace: ns},
			Spec: platformv1beta1.AgentSessionSpec{AgentRef: "helper", ContextID: "c1"}}
		Expect(k8sClient.Create(ctx, session)).To(Succeed())
		store := &GatewayExtProcPushStore{Client: k8sClient}
		scope := sessionrouter.PushScope{Namespace: ns, Agent: "helper", Session: session.Name}

		Expect(store.Put(ctx, scope, sessionrouter.PushConfig{TaskID: "t1", ID: "a", URL: "https://example.com/a", Credentials: "s3cret"})).To(Succeed())
		Expect(store.Put(ctx, scope, sessionrouter.PushConfig{TaskID: "t1", ID: "b", URL: "https://example.com/b"})).To(Succeed())
		Expect(store.Put(ctx, scope, sessionrouter.PushConfig{TaskID: "t2", ID: "a", URL: "https://example.com/c"})).To(Succeed())

		sec := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "agentidp-push-" + session.Name}, sec)).To(Succeed())
		Expect(sec.OwnerReferences).To(HaveLen(1))
		Expect(sec.OwnerReferences[0].Name).To(Equal(session.Name))
		live := &platformv1beta1.AgentSession{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(session), live)).To(Succeed())
		Expect(live.Annotations[platformv1beta1.AnnotationPushTasks]).To(Equal(`["t1","t2"]`))
		Expect(live.Annotations[platformv1beta1.AnnotationPushTasks]).NotTo(ContainSubstring("s3cret"))

		cfgs, err := store.List(ctx, scope, "t1")
		Expect(err).NotTo(HaveOccurred())
		Expect(cfgs).To(HaveLen(2))
		Expect(cfgs[0].Credentials).To(Equal("s3cret"))
		pending, err := store.Pending(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(ContainElements(sessionrouter.PushTask{Scope: scope, TaskID: "t1"}, sessionrouter.PushTask{Scope: scope, TaskID: "t2"}))

		By("deleting one callback keeps the task; its last one, or its end, forgets it")
		Expect(store.Delete(ctx, scope, "t1", "a")).To(BeTrue())
		Expect(store.List(ctx, scope, "t1")).To(HaveLen(1))
		Expect(store.Done(ctx, scope, "t1")).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(session), live)).To(Succeed())
		Expect(live.Annotations[platformv1beta1.AnnotationPushTasks]).To(Equal(`["t2"]`))
		Expect(store.Done(ctx, scope, "t2")).To(Succeed())
		err = k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "agentidp-push-" + session.Name}, sec)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the Secret goes with its last callback")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(session), live)).To(Succeed())
		Expect(live.Annotations).NotTo(HaveKey(platformv1beta1.AnnotationPushTasks))
	})
})
