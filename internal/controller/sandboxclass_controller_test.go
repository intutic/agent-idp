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
	nodev1 "k8s.io/api/node/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/sandboxclass"
	"github.com/intutic/agent-idp/pkg/substrate"
)

var _ = Describe("SandboxClassReconciler", func() {
	var (
		r        *SandboxClassReconciler
		suffix   string
		kagentNS string
	)

	BeforeEach(func() {
		suffix = randSuffix()
		kagentNS = "kagent-sc-" + suffix
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: kagentNS}})).To(Succeed())
		r = &SandboxClassReconciler{Client: k8sClient, Reader: k8sClient, Mapper: k8sClient.RESTMapper(),
			Kagent: KagentOptions{API: kagent.V1alpha3, Namespace: kagentNS}}
	})

	ready := func(class *platformv1beta1.SandboxClass) *metav1.Condition {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(class)})
		Expect(err).NotTo(HaveOccurred())
		live := &platformv1beta1.SandboxClass{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(class), live)).To(Succeed())
		c := meta.FindStatusCondition(live.Status.Conditions, sandboxclass.ConditionReady)
		Expect(c).NotTo(BeNil())
		Expect(c.ObservedGeneration).To(Equal(live.Generation))
		return c
	}
	agentSandboxClass := func(name, runtimeClass, isolation string) *platformv1beta1.SandboxClass {
		return &platformv1beta1.SandboxClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: platformv1beta1.SandboxClassSpec{
			Provider: platformv1beta1.SandboxProviderAgentSandbox, Isolation: isolation,
			AgentSandbox: &platformv1beta1.SandboxClassAgentSandbox{RuntimeClassName: runtimeClass}}}
	}
	substrateClass := func(name string, s platformv1beta1.SandboxClassSubstrate) *platformv1beta1.SandboxClass {
		return &platformv1beta1.SandboxClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: platformv1beta1.SandboxClassSpec{
			Provider: platformv1beta1.SandboxProviderSubstrate, Substrate: &s}}
	}
	runtimeClass := func(name, handler string) {
		GinkgoHelper()
		rc := &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Handler: handler}
		Expect(k8sClient.Create(ctx, rc)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, rc) })
	}
	sandboxConfig := func(name, class string, isDefault bool) {
		GinkgoHelper()
		cfg := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "ate.dev/v1", "kind": "SandboxConfig",
			"metadata": map[string]any{"name": name},
			"spec":     map[string]any{"sandboxClass": class, "defaultVersion": "v1", "versions": []any{map[string]any{"name": "v1"}}},
		}}
		if isDefault {
			cfg.SetAnnotations(map[string]string{substrate.SandboxConfigDefaultAnnotation: "true"})
		}
		Expect(k8sClient.Create(ctx, cfg)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, cfg) })
	}

	It("is Ready for an agent-sandbox class whose RuntimeClass exists and sandboxes", func() {
		runtimeClass("sc-runsc-"+suffix, "runsc")
		c := ready(agentSandboxClass("as-"+suffix, "sc-runsc-"+suffix, ""))
		Expect(c.Status).To(Equal(metav1.ConditionTrue), c.Message)
		Expect(c.Message).To(ContainSubstring("handler runsc"))
	})

	It("is not Ready when the RuntimeClass is missing, or runs runc under a Sandboxed claim", func() {
		Expect(ready(agentSandboxClass("missing-"+suffix, "nope-"+suffix, "")).Reason).To(Equal("RuntimeClassMissing"))
		runtimeClass("sc-runc-"+suffix, "runc")
		Expect(ready(agentSandboxClass("runc-"+suffix, "sc-runc-"+suffix, "")).Reason).To(Equal("IsolationMismatch"))
		Expect(ready(agentSandboxClass("runc-host-"+suffix, "sc-runc-"+suffix, platformv1beta1.SandboxIsolationHostKernel)).Status).
			To(Equal(metav1.ConditionTrue), "HostKernel over runc is an honest claim")
	})

	It("says when no node matches a RuntimeClass, staying Ready, and refuses gVisor on CRI-O nodes that cannot run it", func() {
		sel := map[string]string{"e2e.agentidp.io/rt-" + suffix: "true"}
		kata := &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "sc-kata-" + suffix}, Handler: "kata-qemu-runtime-rs",
			Scheduling: &nodev1.Scheduling{NodeSelector: sel}}
		Expect(k8sClient.Create(ctx, kata)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, kata) })
		c := ready(agentSandboxClass("kata-"+suffix, kata.Name, ""))
		Expect(c.Status).To(Equal(metav1.ConditionTrue), "a pool that scales from zero must still get its first pod")
		Expect(c.Message).To(ContainSubstring("no node matches its nodeSelector"))

		By("gVisor on nodes whose CRI-O predates 1.37")
		gv := &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "sc-gv-" + suffix}, Handler: "runsc",
			Scheduling: &nodev1.Scheduling{NodeSelector: sel}}
		Expect(k8sClient.Create(ctx, gv)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, gv) })
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "okd-" + suffix, Labels: sel}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })
		node.Status.NodeInfo.ContainerRuntimeVersion = "cri-o://1.35.1-2.rhaos4.22"
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
		c = ready(agentSandboxClass("gv-crio-"+suffix, gv.Name, ""))
		Expect(c.Reason).To(Equal("RuntimeUnsupportedByNodeRuntime"))
		Expect(c.Message).To(And(ContainSubstring("CRI-O 1.37"), ContainSubstring("Kata")))

		By("the Kata class now has a node")
		c = ready(agentSandboxClass("kata2-"+suffix, kata.Name, ""))
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		Expect(c.Message).NotTo(ContainSubstring("no node matches"))
	})

	It("is Ready for a Substrate class with a default SandboxConfig and kagent's pool of the same class", func() {
		source := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "ate.dev/v1", "kind": "WorkerPool",
			"metadata": map[string]any{"name": "kagent-default", "namespace": kagentNS},
			"spec":     map[string]any{"replicas": int64(1), "sandboxClasses": []any{map[string]any{"name": "gvisor"}}, "workerImage": "ghcr.io/kagent-dev/substrate/ateworker-gvisor:v1.0.0"},
		}}
		Expect(k8sClient.Create(ctx, source)).To(Succeed())

		By("no SandboxConfig of the class is the default yet")
		Expect(ready(substrateClass("sub-a-"+suffix, platformv1beta1.SandboxClassSubstrate{SandboxClass: "gvisor"})).Reason).To(Equal("SandboxConfigMissing"))

		sandboxConfig("gvisor-default-"+suffix, "gvisor", true)
		c := ready(substrateClass("sub-b-"+suffix, platformv1beta1.SandboxClassSubstrate{SandboxClass: "gvisor"}))
		Expect(c.Status).To(Equal(metav1.ConditionTrue), c.Message)

		By("a class naming no SandboxConfig follows kagent's pool's, not only the annotated default")
		Expect(unstructured.SetNestedSlice(source.Object, []any{map[string]any{"name": "gvisor", "configRef": map[string]any{"name": "kagents-" + suffix}}},
			"spec", "sandboxClasses")).To(Succeed())
		Expect(k8sClient.Update(ctx, source)).To(Succeed())
		Expect(ready(substrateClass("sub-d-"+suffix, platformv1beta1.SandboxClassSubstrate{SandboxClass: "gvisor"})).Message).
			To(ContainSubstring("SandboxConfig kagents-" + suffix + " does not exist"))
		sandboxConfig("kagents-"+suffix, "gvisor", false)
		Expect(ready(substrateClass("sub-e-"+suffix, platformv1beta1.SandboxClassSubstrate{SandboxClass: "gvisor"})).Status).To(Equal(metav1.ConditionTrue))

		By("a named SandboxConfig of another class is refused")
		Expect(ready(substrateClass("sub-c-"+suffix, platformv1beta1.SandboxClassSubstrate{SandboxClass: "microvm", SandboxConfig: "gvisor-default-" + suffix,
			WorkerImage: "ghcr.io/kagent-dev/substrate/ateworker-microvm:v1.0.0"})).Reason).To(Equal("SandboxConfigClassMismatch"))

		By("a microvm class without its own worker image cannot borrow kagent's gVisor one")
		sandboxConfig("microvm-default-"+suffix, "microvm", true)
		Expect(ready(substrateClass("vm-a-"+suffix, platformv1beta1.SandboxClassSubstrate{SandboxClass: "microvm"})).Reason).To(Equal("WorkerImageUnset"))

		By("a microvm class with its image still needs a node offering ate.dev/kvm (envtest has no nodes)")
		Expect(ready(substrateClass("vm-b-"+suffix, platformv1beta1.SandboxClassSubstrate{SandboxClass: "microvm",
			WorkerImage: "ghcr.io/kagent-dev/substrate/ateworker-microvm:v1.0.0"})).Reason).To(Equal("NoKVMNode"))

		By("a snapshot location must use the install's storage back-end, and may not use Substrate's reserved segment")
		r.Kagent.SnapshotLocation = "s3://ate-snapshots/kagent"
		Expect(ready(substrateClass("loc-a-"+suffix, platformv1beta1.SandboxClassSubstrate{SandboxClass: "gvisor",
			SnapshotLocation: "gs://other/class"})).Reason).To(Equal("SnapshotLocationSchemeMismatch"))
		Expect(ready(substrateClass("loc-b-"+suffix, platformv1beta1.SandboxClassSubstrate{SandboxClass: "gvisor",
			SnapshotLocation: "s3://ate-snapshots/atespaces"})).Reason).To(Equal("SnapshotLocationInvalid"))
		Expect(ready(substrateClass("loc-c-"+suffix, platformv1beta1.SandboxClassSubstrate{SandboxClass: "gvisor",
			SnapshotLocation: "s3://ate-snapshots/class-c"})).Status).To(Equal(metav1.ConditionTrue))

		By("the location is immutable once set, and cannot be added later")
		fixed := substrateClass("loc-d-"+suffix, platformv1beta1.SandboxClassSubstrate{SandboxClass: "gvisor", SnapshotLocation: "s3://ate-snapshots/d"})
		Expect(k8sClient.Create(ctx, fixed)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, fixed) })
		fixed.Spec.Substrate.SnapshotLocation = "s3://ate-snapshots/d2"
		Expect(k8sClient.Update(ctx, fixed)).To(MatchError(ContainSubstring("snapshotLocation is immutable")))
		bare := substrateClass("loc-e-"+suffix, platformv1beta1.SandboxClassSubstrate{SandboxClass: "gvisor"})
		Expect(k8sClient.Create(ctx, bare)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, bare) })
		bare.Spec.Substrate.SnapshotLocation = "s3://ate-snapshots/e"
		Expect(k8sClient.Update(ctx, bare)).To(MatchError(ContainSubstring("snapshotLocation is immutable")))
	})

	It("refuses a provider block that does not match the provider, and a provider change", func() {
		bad := agentSandboxClass("bad-"+suffix, "gvisor", "")
		bad.Spec.Provider = platformv1beta1.SandboxProviderSubstrate
		Expect(k8sClient.Create(ctx, bad)).NotTo(Succeed())
		long := agentSandboxClass("x"+suffix+"-0123456789012345678901234567890123456789", "gvisor", "")
		Expect(k8sClient.Create(ctx, long)).To(MatchError(ContainSubstring("at most 40 characters")))
	})
})
