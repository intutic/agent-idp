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
	"context"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/netpolicy"
	"github.com/intutic/agent-idp/pkg/sandbox"
	"github.com/intutic/agent-idp/pkg/sandboxserver"
	"github.com/intutic/agent-idp/pkg/substrate"
	"github.com/intutic/agent-idp/pkg/substrate/ateapipb"
)

// fakeAteAPI is an in-memory ate-api: atespaces, their access policies, templates and actors.
type fakeAteAPI struct {
	ateapipb.ControlClient
	mu        sync.Mutex
	atespaces map[string]bool
	policies  map[string]*ateapipb.AccessPolicy
	templates map[string]*ateapipb.ActorTemplate
	actors    map[string]*ateapipb.Actor
}

func newFakeAteAPI() *fakeAteAPI {
	return &fakeAteAPI{atespaces: map[string]bool{}, policies: map[string]*ateapipb.AccessPolicy{},
		templates: map[string]*ateapipb.ActorTemplate{}, actors: map[string]*ateapipb.Actor{}}
}

func (f *fakeAteAPI) CreateAtespace(_ context.Context, in *ateapipb.CreateAtespaceRequest, _ ...grpc.CallOption) (*ateapipb.Atespace, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.atespaces[in.GetAtespace().GetMetadata().GetName()] {
		return nil, status.Error(codes.AlreadyExists, "exists")
	}
	f.atespaces[in.GetAtespace().GetMetadata().GetName()] = true
	return in.GetAtespace(), nil
}

func (f *fakeAteAPI) GetAtespaceAccessPolicy(_ context.Context, in *ateapipb.GetAtespaceAccessPolicyRequest, _ ...grpc.CallOption) (*ateapipb.AccessPolicy, error) {
	if in.GetName() != "default" { // as ate-api: an access policy is named "default"
		return nil, status.Error(codes.InvalidArgument, "name: Required value")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if p, ok := f.policies[in.GetAtespace().GetName()]; ok {
		return p, nil
	}
	return nil, status.Error(codes.NotFound, "none")
}

func (f *fakeAteAPI) CreateAtespaceAccessPolicy(_ context.Context, in *ateapipb.CreateAtespaceAccessPolicyRequest, _ ...grpc.CallOption) (*ateapipb.AccessPolicy, error) {
	if in.GetAccessPolicy().GetMetadata().GetName() != "default" {
		return nil, status.Error(codes.InvalidArgument, "name: Required value")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.policies[in.GetAtespace().GetName()] = in.GetAccessPolicy()
	return in.GetAccessPolicy(), nil
}

func (f *fakeAteAPI) UpdateAtespaceAccessPolicy(_ context.Context, in *ateapipb.UpdateAtespaceAccessPolicyRequest, _ ...grpc.CallOption) (*ateapipb.AccessPolicy, error) {
	return f.CreateAtespaceAccessPolicy(context.Background(), &ateapipb.CreateAtespaceAccessPolicyRequest{Atespace: in.GetAtespace(), AccessPolicy: in.GetAccessPolicy()})
}

func (f *fakeAteAPI) CreateActorTemplate(_ context.Context, in *ateapipb.CreateActorTemplateRequest, _ ...grpc.CallOption) (*ateapipb.ActorTemplate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name := in.GetActorTemplate().GetMetadata().GetName()
	if _, ok := f.templates[name]; ok {
		return nil, status.Error(codes.AlreadyExists, "exists")
	}
	f.templates[name] = in.GetActorTemplate()
	return in.GetActorTemplate(), nil
}

func (f *fakeAteAPI) ListActorTemplates(_ context.Context, _ *ateapipb.ListActorTemplatesRequest, _ ...grpc.CallOption) (*ateapipb.ListActorTemplatesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &ateapipb.ListActorTemplatesResponse{}
	for _, t := range f.templates {
		out.ActorTemplates = append(out.ActorTemplates, t)
	}
	return out, nil
}

func (f *fakeAteAPI) DeleteActorTemplate(_ context.Context, in *ateapipb.DeleteActorTemplateRequest, _ ...grpc.CallOption) (*ateapipb.ActorTemplate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.templates, in.GetActorTemplate().GetName())
	return &ateapipb.ActorTemplate{}, nil
}

func (f *fakeAteAPI) ListActors(_ context.Context, _ *ateapipb.ListActorsRequest, _ ...grpc.CallOption) (*ateapipb.ListActorsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &ateapipb.ListActorsResponse{}
	for _, a := range f.actors {
		out.Actors = append(out.Actors, a)
	}
	return out, nil
}

func (f *fakeAteAPI) GetActor(_ context.Context, in *ateapipb.GetActorRequest, _ ...grpc.CallOption) (*ateapipb.Actor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a, ok := f.actors[in.GetActor().GetName()]; ok && a.GetMetadata().GetAtespace() == in.GetActor().GetAtespace() {
		return a, nil
	}
	return nil, status.Error(codes.NotFound, "no actor")
}

func (f *fakeAteAPI) DeleteActor(_ context.Context, in *ateapipb.DeleteActorRequest, _ ...grpc.CallOption) (*ateapipb.Actor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.actors, in.GetActor().GetName())
	return &ateapipb.Actor{}, nil
}

var _ = Describe("SandboxServiceReconciler on a sandbox class", func() {
	const digestImage = "python@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	var (
		ns, class string
		api       *fakeAteAPI
		r         *SandboxServiceReconciler
		ss        *platformv1beta1.SandboxService
	)
	reconcileOnce := func() {
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ss)})
		Expect(err).NotTo(HaveOccurred())
	}
	readyCond := func() metav1.Condition {
		out := &platformv1beta1.SandboxService{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), out)).To(Succeed())
		for _, c := range out.Status.Conditions {
			if c.Type == "Ready" {
				return c
			}
		}
		return metav1.Condition{}
	}
	BeforeEach(func() {
		ns, class = "sbx-sub-"+randSuffix(), "sub-"+randSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		sc := &platformv1beta1.SandboxClass{ObjectMeta: metav1.ObjectMeta{Name: class}, Spec: platformv1beta1.SandboxClassSpec{
			Provider: platformv1beta1.SandboxProviderSubstrate, Substrate: &platformv1beta1.SandboxClassSubstrate{SandboxClass: "gvisor"}}}
		Expect(k8sClient.Create(ctx, sc)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, sc) })
		sc.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Test",
			ObservedGeneration: sc.Generation, LastTransitionTime: metav1.Now()}}
		Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())
		api = newFakeAteAPI()
		r = &SandboxServiceReconciler{Client: k8sClient, Applier: NewApplier(k8sClient, k8sClient.Scheme()), Image: "ghcr.io/intutic/sandbox-server:test",
			ExecImage: "ghcr.io/intutic/sandbox-exec:test", SubstrateExecImage: "localhost:5001/sandbox-exec@sha256:aa",
			APIServerEgress: netpolicy.APIServerEgress{Mode: "cidr", CIDRs: []string{"172.18.0.2/32"}, Port: 6443},
			Substrate:       api, Relay: SubstrateRelayOptions{URL: "http://relay:8094", Namespace: "agentidp-system", Port: 8094}}
		ss = &platformv1beta1.SandboxService{
			ObjectMeta: metav1.ObjectMeta{Name: "tf", Namespace: ns},
			Spec: platformv1beta1.SandboxServiceSpec{
				Flavor: platformv1beta1.SandboxServiceFlavorTrueForge, TrueForge: platformv1beta1.SandboxServiceTrueForge{TenantName: "acme"},
				Callers: []string{"trueforge"}, ClassName: class, Image: digestImage,
			},
		}
	})

	It("refuses what an actor cannot honour at reconcile, and a changed class at admission", func() {
		// CEL cannot read the class's provider, so these are reconcile's (an agent-sandbox class
		// takes egressCIDRs and any image).
		ss.Spec.EgressCIDRs = []string{"10.0.0.0/8"}
		Expect(k8sClient.Create(ctx, ss)).To(Succeed())
		reconcileOnce()
		reconcileOnce()
		Expect(readyCond().Reason).To(Equal(reasonSandboxServiceInvalid))
		Expect(readyCond().Message).To(ContainSubstring("codeMode and egressCIDRs are not available"))

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), ss)).To(Succeed())
		ss.Spec.EgressCIDRs, ss.Spec.Image = nil, "python:3.12"
		Expect(k8sClient.Update(ctx, ss)).To(Succeed())
		reconcileOnce()
		Expect(readyCond().Message).To(ContainSubstring("pinned by digest"))

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), ss)).To(Succeed())
		ss.Spec.ClassName = "other"
		Expect(k8sClient.Update(ctx, ss)).To(MatchError(ContainSubstring("fixed for the service's lifetime")))
	})

	It("without Substrate's API reports NotConfigured and holds no finalizer, so it deletes cleanly", func() {
		r.Substrate = nil
		Expect(k8sClient.Create(ctx, ss)).To(Succeed())
		reconcileOnce()
		reconcileOnce()
		Expect(readyCond().Reason).To(Equal(reasonSandboxServiceNotConfigured))
		Expect(k8sClient.Delete(ctx, ss)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), &platformv1beta1.SandboxService{}))
		}).Should(BeTrue())
	})

	It("waits for the class's WorkerPool, then serves through a template, and on deletion removes the actors first", func() {
		Expect(k8sClient.Create(ctx, ss)).To(Succeed())
		reconcileOnce() // adds the finalizer
		reconcileOnce()
		Expect(readyCond().Reason).To(Equal(reasonSandboxServiceStarting))
		Expect(readyCond().Message).To(ContainSubstring("WorkerPool " + substrate.ClassPoolName(r.Kagent.workerPool(), class)))

		pool := &unstructured.Unstructured{}
		pool.SetGroupVersionKind(substrate.WorkerPoolGVK)
		pool.SetNamespace(ns)
		pool.SetName(substrate.ClassPoolName(r.Kagent.workerPool(), class))
		Expect(unstructured.SetNestedField(pool.Object, int64(1), "spec", "replicas")).To(Succeed())
		Expect(unstructured.SetNestedSlice(pool.Object, []any{map[string]any{"name": "gvisor"}}, "spec", "sandboxClasses")).To(Succeed())
		Expect(unstructured.SetNestedField(pool.Object, "ghcr.io/kagent-dev/substrate/ateworker-gvisor:v1.0.0", "spec", "workerImage")).To(Succeed())
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		reconcileOnce()

		By("the atespace, the server's role in it, the template and the namespace's API access")
		Expect(api.atespaces[ns]).To(BeTrue())
		Expect(api.policies[ns].GetBindings()).To(ContainElement(HaveField("Members", ContainElement(serverPrincipal(ss)))))
		Expect(api.templates).To(HaveLen(1))
		var template string
		for name := range api.templates {
			template = name
		}
		Expect(template).To(HavePrefix("sbxt-tf-"))
		nsObj := &corev1.Namespace{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: ns}, nsObj)).To(Succeed())
		Expect(nsObj.Labels).To(HaveKeyWithValue(substrate.APIAccessLabel, "true"))

		By("the server, pointed at the template and the relay; no SandboxTemplate or warm pool")
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: sandboxserver.ServerName("tf")}, dep)).To(Succeed())
		env := map[string]string{}
		for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
			env[e.Name] = e.Value
		}
		Expect(env).To(HaveKeyWithValue("SANDBOX_SUBSTRATE_TEMPLATE", template))
		Expect(env).To(HaveKeyWithValue("SANDBOX_SUBSTRATE_RELAY_URL", "http://relay:8094"))
		Expect(env).NotTo(HaveKey("SANDBOX_WARM_POOL"))
		st := &unstructured.Unstructured{}
		st.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: sandboxserver.PoolName("tf")}, st))).To(BeTrue())

		By("counting its actors, suspended ones too")
		api.actors["sbx-1"] = &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Atespace: ns, Name: "sbx-1"},
			ActorTemplate: &ateapipb.ObjectRef{Atespace: ns, Name: template},
			Status:        &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED}}
		api.actors["kagent-agent"] = &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Atespace: ns, Name: "kagent-agent"},
			ActorTemplate: &ateapipb.ObjectRef{Atespace: ns, Name: "kagent-x"}}
		reconcileOnce()
		out := &platformv1beta1.SandboxService{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), out)).To(Succeed())
		Expect(out.Status.ActiveSandboxes).To(Equal(int32(1)))

		By("deleting: actors, then templates and the role, then the finalizer")
		Expect(k8sClient.Delete(ctx, ss)).To(Succeed())
		reconcileOnce()
		Expect(api.actors).To(HaveKey("kagent-agent"))
		Expect(api.actors).NotTo(HaveKey("sbx-1"))
		reconcileOnce()
		Expect(api.templates).To(BeEmpty())
		for _, b := range api.policies[ns].GetBindings() {
			Expect(strings.Join(b.GetMembers(), ",")).NotTo(ContainSubstring(sandboxserver.ServerName("tf")))
		}
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), &platformv1beta1.SandboxService{}))).To(BeTrue())
	})
})
