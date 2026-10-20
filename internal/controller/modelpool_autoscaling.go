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
	"encoding/json"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch;create;update;patch;delete

// replicasHandoffFieldManager holds a Standalone Deployment's spec.replicas for the moment the
// pool's own apply lets go of it, when the pool gains an HPA (see handOffReplicas).
const replicasHandoffFieldManager = "agentidp-replicas-handoff"

// defaultTargetCPUUtilization is a Standalone pool's HPA target when the pool sets none.
const defaultTargetCPUUtilization int32 = 80

// buildPoolHPA renders the HorizontalPodAutoscaler of a Standalone pool whose maxReplicas lies above
// its floor: deployment's replicas between the floor and maxReplicas, toward the target average CPU
// utilization of each replica's CPU request.
func buildPoolHPA(pool *platformv1beta1.ModelPool, deployment string) *autoscalingv2.HorizontalPodAutoscaler {
	target := defaultTargetCPUUtilization
	if t := pool.Spec.Autoscaling.TargetCPUUtilizationPercentage; t != nil {
		target = *t
	}
	return &autoscalingv2.HorizontalPodAutoscaler{
		TypeMeta:   metav1.TypeMeta{APIVersion: "autoscaling/v2", Kind: "HorizontalPodAutoscaler"},
		ObjectMeta: metav1.ObjectMeta{Name: deployment, Namespace: pool.Namespace, Labels: map[string]string{platformv1beta1.LabelModelPool: pool.Name}},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: deployment},
			MinReplicas:    ptr.To(pool.Spec.Autoscaling.StandaloneReplicas()),
			MaxReplicas:    pool.Spec.Autoscaling.MaxReplicas,
			Metrics: []autoscalingv2.MetricSpec{{
				Type: autoscalingv2.ResourceMetricSourceType,
				Resource: &autoscalingv2.ResourceMetricSource{Name: corev1.ResourceCPU, Target: autoscalingv2.MetricTarget{
					Type: autoscalingv2.UtilizationMetricType, AverageUtilization: ptr.To(target)}},
			}},
		},
	}
}

// reconcilePoolHPA applies a Standalone pool's HPA when it scales, and removes one left from before
// when it no longer does.
func (r *ModelPoolReconciler) reconcilePoolHPA(ctx context.Context, pool *platformv1beta1.ModelPool, deployment string) error {
	if pool.Spec.Autoscaling.StandaloneHPA() {
		if err := r.Applier.Apply(ctx, buildPoolHPA(pool, deployment), pool); err != nil {
			return fmt.Errorf("applying the pool's HorizontalPodAutoscaler: %w", err)
		}
		return nil
	}
	stale := &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Name: deployment, Namespace: pool.Namespace}}
	if err := r.Delete(ctx, stale); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("removing the pool's HorizontalPodAutoscaler: %w", err)
	}
	return nil
}

// handOffReplicas runs before a Standalone Deployment is applied without spec.replicas, the HPA's
// to set from now on. Server-side apply deletes a field its only owner stops applying, which would
// default the Deployment to one replica until the HPA scales it back; so while the pool's own field
// manager still owns spec.replicas, a second manager first applies the current value. That manager
// keeps it until the HPA's first scale takes the field over.
func (r *ModelPoolReconciler) handOffReplicas(ctx context.Context, namespace, name string) error {
	cur := &appsv1.Deployment{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, cur); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("reading the Standalone Deployment: %w", err)
	}
	if cur.Spec.Replicas == nil || !ownsReplicas(cur.ManagedFields, platformv1beta1.FieldManager) {
		return nil
	}
	hold := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": name, "namespace": namespace},
		"spec":     map[string]any{"replicas": int64(*cur.Spec.Replicas)},
	}}
	if err := r.Patch(ctx, hold, client.Apply, //nolint:staticcheck // see Applier.Apply
		client.FieldOwner(replicasHandoffFieldManager), client.ForceOwnership); err != nil {
		return fmt.Errorf("handing the Standalone Deployment's replicas to its HPA: %w", err)
	}
	return nil
}

// ownsReplicas reports whether manager's apply owns a Deployment's spec.replicas.
func ownsReplicas(fields []metav1.ManagedFieldsEntry, manager string) bool {
	for _, f := range fields {
		if f.Manager != manager || f.Operation != metav1.ManagedFieldsOperationApply || f.FieldsV1 == nil {
			continue
		}
		var set struct {
			Spec map[string]json.RawMessage `json:"f:spec"`
		}
		if json.Unmarshal(f.FieldsV1.GetRawBytes(), &set) == nil {
			if _, ok := set.Spec["f:replicas"]; ok {
				return true
			}
		}
	}
	return false
}
