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
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/pipelinerunner"
)

// fakePipelineRunner is an in-memory pipelinerunner.Runner double — the same "fake the
// external dependency, exercise the real reconciler logic" pattern as
// fakeLiteLLMKeyServer (kagent_reconcilers_test.go): the interesting behavior under test is
// ModelArtifactReconciler/ModelBuildReconciler's own state machine (checksum verification,
// license gate, phase mapping), not Argo's CRD mechanics — those are covered by
// pkg/pipelinerunner/argo's own unit tests and this milestone's live e2e verification.
type fakePipelineRunner struct {
	runs       map[string]pipelinerunner.RunRef // owner key -> ref
	phases     map[string]pipelinerunner.Phase  // ref name -> phase
	messages   map[string]string
	outputs    map[string]map[string]string
	cancelled  map[string]bool
	submitErr  error
	queueNames map[string]string // owner key -> SubmitOptions.QueueName, for M12e assertions
	params     map[string]map[string]string
}

func newFakePipelineRunner() *fakePipelineRunner {
	return &fakePipelineRunner{
		runs:       map[string]pipelinerunner.RunRef{},
		phases:     map[string]pipelinerunner.Phase{},
		messages:   map[string]string{},
		outputs:    map[string]map[string]string{},
		cancelled:  map[string]bool{},
		queueNames: map[string]string{},
		params:     map[string]map[string]string{},
	}
}

func ownerKey(o pipelinerunner.OwnerRef) string { return o.Kind + "/" + o.Namespace + "/" + o.Name }

func (f *fakePipelineRunner) Submit(
	_ context.Context, templateRef string, params map[string]string,
	owner pipelinerunner.OwnerRef, opts pipelinerunner.SubmitOptions,
) (pipelinerunner.RunRef, error) {
	if f.submitErr != nil {
		return pipelinerunner.RunRef{}, f.submitErr
	}
	ref := pipelinerunner.RunRef{Name: templateRef + "-" + ownerKey(owner), Namespace: "agentidp-pipelines"}
	f.runs[ownerKey(owner)] = ref
	f.params[ownerKey(owner)] = params
	f.phases[ref.Name] = pipelinerunner.PhasePending
	f.queueNames[ownerKey(owner)] = opts.QueueName
	return ref, nil
}

func (f *fakePipelineRunner) FindByOwner(
	_ context.Context, owner pipelinerunner.OwnerRef,
) (pipelinerunner.RunRef, bool, error) {
	ref, ok := f.runs[ownerKey(owner)]
	return ref, ok, nil
}

func (f *fakePipelineRunner) Status(_ context.Context, ref pipelinerunner.RunRef) (pipelinerunner.Phase, string, error) {
	return f.phases[ref.Name], f.messages[ref.Name], nil
}

func (f *fakePipelineRunner) Outputs(_ context.Context, ref pipelinerunner.RunRef) (map[string]string, error) {
	return f.outputs[ref.Name], nil
}

func (f *fakePipelineRunner) Cancel(_ context.Context, ref pipelinerunner.RunRef) error {
	f.cancelled[ref.Name] = true
	return nil
}

// setResult marks the run submitted for owner as Succeeded with the given outputs, or
// Failed with message when outputs is nil.
func (f *fakePipelineRunner) setResult(owner pipelinerunner.OwnerRef, outputs map[string]string, message string) {
	ref := f.runs[ownerKey(owner)]
	if outputs != nil {
		f.phases[ref.Name] = pipelinerunner.PhaseSucceeded
		f.outputs[ref.Name] = outputs
		return
	}
	f.phases[ref.Name] = pipelinerunner.PhaseFailed
	f.messages[ref.Name] = message
}

// testSourceTypeHuggingFace/testArtifactFormat are shared across this file and
// modelpool_controller_test.go's fixtures.
const (
	testSourceTypeHuggingFace = "huggingface"
	testArtifactFormat        = "safetensors"
)

var _ = Describe("ModelArtifactReconciler", func() {
	ctx := context.Background()

	newArtifact := func(name string, provenance platformv1beta1.ModelArtifactProvenance) *platformv1beta1.ModelArtifact {
		return &platformv1beta1.ModelArtifact{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.ModelArtifactSpec{
				Source:     platformv1beta1.SourceRef{Type: testSourceTypeHuggingFace, Ref: "Qwen/Qwen2.5-0.5B"},
				Format:     testArtifactFormat,
				Provenance: provenance,
			},
		}
	}

	reconcileUntilTerminal := func(r *ModelArtifactReconciler, name string) *platformv1beta1.ModelArtifact {
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		for range 5 {
			_, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			ma := &platformv1beta1.ModelArtifact{}
			Expect(k8sClient.Get(ctx, req.NamespacedName, ma)).To(Succeed())
			if ma.Status.Phase == platformv1beta1.PhaseReady || ma.Status.Phase == platformv1beta1.PhaseFailed {
				return ma
			}
		}
		Fail(fmt.Sprintf("ModelArtifact %s did not reach a terminal phase within 5 reconciles", name))
		return nil
	}

	It("does nothing but add the finalizer when no Runner is configured", func() {
		name := "no-runner-" + randSuffix()
		ma := newArtifact(name, platformv1beta1.ModelArtifactProvenance{})
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		r := &ModelArtifactReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, req.NamespacedName, ma)).To(Succeed())
		Expect(ma.Status.Phase).To(BeEmpty(), "no Runner means no pipeline submission at all")
	})

	It("trusts the observed checksum on first use when spec.provenance.sha256 is unset", func() {
		name := "tofu-" + randSuffix()
		ma := newArtifact(name, platformv1beta1.ModelArtifactProvenance{})
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		runner := newFakePipelineRunner()
		r := &ModelArtifactReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Runner: runner}

		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, err := r.Reconcile(ctx, req) // adds finalizer
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, req) // submits
		Expect(err).NotTo(HaveOccurred())

		owner := pipelinerunner.OwnerRef{Kind: ownerKindModelArtifact, Namespace: testDefaultNamespace, Name: name}
		runner.setResult(owner, map[string]string{outputKeySHA256: "observed-abc", outputKeyLicense: "mit", outputKeyURI: "s3://models/" + ma.Namespace + "/" + ma.Name}, "")

		got := reconcileUntilTerminal(r, name)
		Expect(got.Status.Phase).To(Equal(platformv1beta1.PhaseReady))
		Expect(got.Status.ObservedSHA256).To(Equal("observed-abc"))
		Expect(got.Status.URI).To(Equal("s3://models/"+ma.Namespace+"/"+ma.Name), "the run's reported location, not a placeholder")
		verified := apimeta.FindStatusCondition(got.Status.Conditions, platformv1beta1.ConditionVerified)
		Expect(verified).NotTo(BeNil())
		Expect(verified.Status).To(Equal(metav1.ConditionTrue))
		Expect(verified.Reason).To(Equal("TrustOnFirstUse"))
	})

	// Argo keeps a bounded number of finished Workflows. Once a finished run is pruned the
	// reconciler no longer finds it, and must not onboard the artifact again on its next pass
	// (an operator restart re-reconciles every object).
	It("never submits a second run once the artifact's run finished and was pruned", func() {
		name := "pruned-" + randSuffix()
		ma := newArtifact(name, platformv1beta1.ModelArtifactProvenance{})
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		runner := newFakePipelineRunner()
		r := &ModelArtifactReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Runner: runner}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		owner := pipelinerunner.OwnerRef{Kind: ownerKindModelArtifact, Namespace: testDefaultNamespace, Name: name}
		runner.setResult(owner, map[string]string{outputKeySHA256: "abc", outputKeyLicense: "mit", outputKeyURI: "s3://models/x"}, "")
		Expect(reconcileUntilTerminal(r, name).Status.Phase).To(Equal(platformv1beta1.PhaseReady))

		delete(runner.runs, ownerKey(owner)) // Argo pruned the finished Workflow
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(runner.runs).NotTo(HaveKey(ownerKey(owner)), "a finished artifact was onboarded again")
		Expect(k8sClient.Get(ctx, req.NamespacedName, ma)).To(Succeed())
		Expect(ma.Status.Phase).To(Equal(platformv1beta1.PhaseReady))
	})

	It("fails Verified on a checksum mismatch", func() {
		name := "mismatch-" + randSuffix()
		ma := newArtifact(name, platformv1beta1.ModelArtifactProvenance{SHA256: "expected-xyz"})
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		runner := newFakePipelineRunner()
		r := &ModelArtifactReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Runner: runner}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, _ = r.Reconcile(ctx, req)
		_, _ = r.Reconcile(ctx, req)

		owner := pipelinerunner.OwnerRef{Kind: ownerKindModelArtifact, Namespace: testDefaultNamespace, Name: name}
		runner.setResult(owner, map[string]string{outputKeySHA256: "observed-different", outputKeyLicense: "mit", outputKeyURI: "s3://models/x/y"}, "")

		got := reconcileUntilTerminal(r, name)
		Expect(got.Status.Phase).To(Equal(platformv1beta1.PhaseFailed))
		verified := apimeta.FindStatusCondition(got.Status.Conditions, platformv1beta1.ConditionVerified)
		Expect(verified.Status).To(Equal(metav1.ConditionFalse))
		Expect(verified.Reason).To(Equal("ChecksumMismatch"))
	})

	It("blocks LicenseApproved when the detected license is not in the allow-list", func() {
		name := "license-block-" + randSuffix()
		ma := newArtifact(name, platformv1beta1.ModelArtifactProvenance{
			LicenseGate: platformv1beta1.LicenseGate{Allow: []string{"apache-2.0"}, OnViolation: "block"},
		})
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		runner := newFakePipelineRunner()
		r := &ModelArtifactReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Runner: runner}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, _ = r.Reconcile(ctx, req)
		_, _ = r.Reconcile(ctx, req)

		owner := pipelinerunner.OwnerRef{Kind: ownerKindModelArtifact, Namespace: testDefaultNamespace, Name: name}
		runner.setResult(owner, map[string]string{outputKeySHA256: "abc", outputKeyLicense: "gpl-3.0", outputKeyURI: "s3://models/x/y"}, "")

		got := reconcileUntilTerminal(r, name)
		Expect(got.Status.Phase).To(Equal(platformv1beta1.PhaseFailed))
		license := apimeta.FindStatusCondition(got.Status.Conditions, platformv1beta1.ConditionLicenseApproved)
		Expect(license.Status).To(Equal(metav1.ConditionFalse))
		Expect(license.Reason).To(Equal("LicenseBlocked"))
	})

	It("reports OnboardingFailed when the pipeline run fails", func() {
		name := "onboard-fail-" + randSuffix()
		ma := newArtifact(name, platformv1beta1.ModelArtifactProvenance{})
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		runner := newFakePipelineRunner()
		r := &ModelArtifactReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Runner: runner}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, _ = r.Reconcile(ctx, req)
		_, _ = r.Reconcile(ctx, req)

		owner := pipelinerunner.OwnerRef{Kind: ownerKindModelArtifact, Namespace: testDefaultNamespace, Name: name}
		runner.setResult(owner, nil, "download step exited 1")

		got := reconcileUntilTerminal(r, name)
		Expect(got.Status.Phase).To(Equal(platformv1beta1.PhaseFailed))
		verified := apimeta.FindStatusCondition(got.Status.Conditions, platformv1beta1.ConditionVerified)
		Expect(verified.Status).To(Equal(metav1.ConditionFalse))
		Expect(verified.Reason).To(Equal("OnboardingFailed"))
	})

	It("cancels the in-flight run on deletion", func() {
		name := "cancel-" + randSuffix()
		ma := newArtifact(name, platformv1beta1.ModelArtifactProvenance{})
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())

		runner := newFakePipelineRunner()
		r := &ModelArtifactReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Runner: runner}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testDefaultNamespace, Name: name}}
		_, _ = r.Reconcile(ctx, req)
		_, _ = r.Reconcile(ctx, req) // submits, still Pending

		owner := pipelinerunner.OwnerRef{Kind: ownerKindModelArtifact, Namespace: testDefaultNamespace, Name: name}
		ref := runner.runs[ownerKey(owner)]

		Expect(k8sClient.Delete(ctx, ma)).To(Succeed())
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		Expect(runner.cancelled[ref.Name]).To(BeTrue())
		Expect(k8sClient.Get(ctx, req.NamespacedName, ma)).To(HaveOccurred(), "finalizer removal should let the object be gone")
	})
})
