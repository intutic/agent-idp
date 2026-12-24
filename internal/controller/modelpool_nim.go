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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/backends/hardware"
	"github.com/intutic/agent-idp/pkg/kai"
	"github.com/intutic/agent-idp/pkg/nim"
)

// +kubebuilder:rbac:groups=apps.nvidia.com,resources=nimservices,verbs=get;list;watch;create;update;patch;delete

// reasonNIMUnsupported is a NIM pool's Serving reason when its spec asks what a NIM does not do.
const reasonNIMUnsupported = "UnsupportedOnNIM"

// nimClassOf is pool's ServingClass when its provider is nim, else nil.
func (r *ModelPoolReconciler) nimClassOf(ctx context.Context, pool *platformv1beta1.ModelPool) (*platformv1beta1.ServingClass, error) {
	if pool.Spec.Serving.ClassName == "" {
		return nil, nil
	}
	class := &platformv1beta1.ServingClass{}
	if err := r.Get(ctx, client.ObjectKey{Name: pool.Spec.Serving.ClassName}, class); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if class.Spec.Provider != platformv1beta1.ServingProviderNIM || class.Spec.NIM == nil {
		return nil, nil
	}
	return class, nil
}

// nimRefusal is nim.Refusal, the artifact being a NIM image, and a KAI share only where KAI caps
// the share's GPU memory: a NIM sizes its engine to the whole GPU it sees.
func (r *ModelPoolReconciler) nimRefusal(pool *platformv1beta1.ModelPool, artifact *platformv1beta1.ModelArtifact) string {
	if msg := nim.Refusal(&pool.Spec); msg != "" {
		return msg
	}
	if hardware.MemoryShare(pool.Spec.Hardware, r.kaiMemoryIsolated()) != "" {
		if hardware.KAIShare(pool.Spec.Hardware) {
			return "a NIM sizes its engine to the whole GPU it sees: a KAI share needs KAI's HamiCore mode (the chart's kai.gpuSharingMode), " +
				"which caps the GPU memory a shared pod sees at its share; drop hardware.fractional kai otherwise"
		}
		return "a NIM sizes its engine to the whole GPU it sees and cannot keep to hardware.gpuFraction: drop it"
	}
	if artifact.Spec.Format != "image" {
		return fmt.Sprintf("ModelArtifact %s is %s, not a NIM image (source type oci, format image)", artifact.Name, artifact.Spec.Format)
	}
	return ""
}

// reconcileNIM serves pool as the NIMService of its artifact's NIM image (M67): pinned to the
// manifest onboarding verified, with the class's Secrets, the pool's GPUs and placement, behind the
// pool's NetworkPolicy, registered in the router once the NIM is Ready.
func (r *ModelPoolReconciler) reconcileNIM(ctx context.Context, pool *platformv1beta1.ModelPool, artifact *platformv1beta1.ModelArtifact,
	class *platformv1beta1.ServingClass) (ctrl.Result, error) {
	refuse := func(reason, msg string) (ctrl.Result, error) {
		setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionServing, metav1.ConditionFalse, reason, msg)
		return ctrl.Result{}, r.Status().Update(ctx, pool)
	}
	if !conditionTrue(class.Status.Conditions, "Ready") {
		setCondition(&pool.Status.Conditions, pool.Generation, conditionServingClassReady, metav1.ConditionFalse, "ServingClassNotReady",
			"ServingClass "+class.Name+" is not Ready: "+conditionMessage(class.Status.Conditions, "Ready"))
		return ctrl.Result{RequeueAfter: modelPoolRequeueInterval}, r.Status().Update(ctx, pool)
	}
	setCondition(&pool.Status.Conditions, pool.Generation, conditionServingClassReady, metav1.ConditionTrue, "Served", "")
	if msg := r.nimRefusal(pool, artifact); msg != "" {
		return refuse(reasonNIMUnsupported, msg)
	}
	repository, tag, err := nim.ImageOf(artifact.Spec.Source.Ref, artifact.Status.URI)
	if err != nil {
		return refuse(reasonNIMUnsupported, err.Error())
	}
	queue, problem, err := r.kaiQueue(ctx, pool)
	if err != nil {
		return ctrl.Result{}, err
	}
	if problem != "" {
		return r.waitForKAIQueue(ctx, pool, problem)
	}
	placement := nim.Placement{}
	if queue != "" {
		placement = nim.Placement{SchedulerName: kai.SchedulerName, Labels: map[string]string{kai.QueueLabel: queue}}
	}
	if err := r.Applier.Apply(ctx, nim.BuildNIMService(pool, repository, tag, class.Spec.NIM, placement), pool); err != nil {
		return ctrl.Result{}, fmt.Errorf("applying NIMService: %w", err)
	}
	if err := r.applyPoolNetworkPolicy(ctx, pool, nim.ServingPort, false); err != nil {
		return ctrl.Result{}, err
	}

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(nim.NIMServiceGVK)
	if err := r.Get(ctx, client.ObjectKey{Namespace: pool.Namespace, Name: pool.Name}, live); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	st := nim.ReadStatus(live)
	pool.Status.ServingEndpoint = nim.Endpoint(pool)
	if !st.Ready {
		pool.Status.Replicas = 0
		pool.Status.HeadReady = false
		reason, msg := "NIMServiceNotReady", st.Message
		if st.Failed {
			reason = "NIMServiceFailed"
		}
		why, err := r.unschedulable(ctx, pool.Namespace, nim.PodSelector(pool.Name))
		if err != nil {
			return ctrl.Result{}, err
		}
		if why != "" {
			reason, msg = reasonUnschedulable, why
		}
		setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionServing, metav1.ConditionFalse, reason, msg)
		return ctrl.Result{RequeueAfter: modelPoolRequeueInterval}, r.Status().Update(ctx, pool)
	}
	// The router calls the pool's model by baseModel: it must be the name the NIM serves.
	if st.Model != "" && st.Model != pool.Spec.BaseModel {
		return refuse("BaseModelMismatch", fmt.Sprintf("the NIM serves its model as %q: set spec.baseModel to it, which the router sends", st.Model))
	}
	available, _, _ := unstructured.NestedInt64(live.Object, "status", "availableReplicas")
	pool.Status.Replicas = int32(available)
	pool.Status.HeadReady = true
	setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionServing, metav1.ConditionTrue, "NIMServiceReady", "")
	registerErr := r.registerRouter(ctx, pool, pool.Status.ServingEndpoint, poolUpstreamAPIKey, nil)
	if err := r.Status().Update(ctx, pool); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: modelPoolRequeueInterval}, registerErr
}
