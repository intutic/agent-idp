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
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=keda.sh,resources=scaledobjects,verbs=get;list;watch;create;update;patch;delete

// scaledObjectGVK is KEDA's ScaledObject, a QueueDepth pool's autoscaler.
var scaledObjectGVK = schema.GroupVersionKind{Group: "keda.sh", Version: "v1alpha1", Kind: "ScaledObject"}

// defaultPrometheusNamespace and defaultPrometheusAddress are where hack/kind/bootstrap.sh installs
// Prometheus (the prometheus-community chart, release "prometheus").
const (
	defaultPrometheusNamespace = "monitoring"
	defaultPrometheusAddress   = "http://prometheus-server.monitoring.svc.cluster.local"
)

func (r *ModelPoolReconciler) prometheusNamespace() string {
	return cmp.Or(r.PrometheusNamespace, defaultPrometheusNamespace)
}

// replicasHandoffFieldManager holds a Standalone Deployment's spec.replicas for the moment the
// pool's own apply lets go of it, when the pool gains an HPA (see handOffReplicas).
const replicasHandoffFieldManager = "agentidp-replicas-handoff"

// defaultTargetCPUUtilization is a Standalone pool's HPA target when the pool sets none.
const defaultTargetCPUUtilization int32 = 80

func targetCPU(pool *platformv1beta1.ModelPool) int32 {
	return ptr.Deref(pool.Spec.Autoscaling.TargetCPUUtilizationPercentage, defaultTargetCPUUtilization)
}

// buildPoolHPA renders the HorizontalPodAutoscaler of a Standalone pool whose maxReplicas lies above
// its floor: deployment's replicas between the floor and maxReplicas, toward the target average CPU
// utilization of each replica's CPU request.
func buildPoolHPA(pool *platformv1beta1.ModelPool, deployment string) *autoscalingv2.HorizontalPodAutoscaler {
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
					Type: autoscalingv2.UtilizationMetricType, AverageUtilization: ptr.To(targetCPU(pool))}},
			}},
		},
	}
}

// deploymentPodSuffix matches what a Deployment adds to its name to name its pods.
const deploymentPodSuffix = "-[a-z0-9]+-[a-z0-9]+"

// queueQuery is the PromQL a QueueDepth pool scales on: the requests waiting and running across
// deployment's pods, which KEDA divides by the replica count and holds at targetQueueDepth.
func queueQuery(pool *platformv1beta1.ModelPool, deployment string) string {
	metrics := `vllm:num_requests_(waiting|running)`
	if pool.Spec.Serving.Engine == platformv1beta1.ServingEngineSGLang {
		metrics = `sglang:num_(queue|running)_reqs`
	}
	return fmt.Sprintf(`sum({__name__=~%q, namespace=%q, pod=~%q})`, metrics, pool.Namespace, deployment+deploymentPodSuffix)
}

// buildPoolScaledObject renders the KEDA ScaledObject of a Standalone pool that scales on its
// engine's queue: deployment's replicas between the floor and maxReplicas, toward targetQueueDepth
// requests per replica, as prometheus reports them. KEDA runs an HPA of its own for it. With an
// interceptorScaler the floor is zero, and the requests at the interceptor count beside the pool's
// own metric (its CPU utilization, unless it scales on the queue).
func buildPoolScaledObject(pool *platformv1beta1.ModelPool, deployment, prometheus, interceptorScaler string) *unstructured.Unstructured {
	floor := pool.Spec.Autoscaling.StandaloneReplicas()
	var triggers []any
	if pool.Spec.Autoscaling.ScalesOnQueueDepth() {
		triggers = append(triggers, map[string]any{
			"type": "prometheus",
			"metadata": map[string]any{
				"serverAddress": cmp.Or(prometheus, defaultPrometheusAddress),
				"query":         queueQuery(pool, deployment),
				"threshold":     strconv.Itoa(int(max(pool.Spec.Autoscaling.TargetQueueDepth, 1))),
			},
		})
	}
	if interceptorScaler != "" {
		floor = 0
		if pool.Spec.Autoscaling.StandaloneHPA() && !pool.Spec.Autoscaling.ScalesOnQueueDepth() {
			triggers = append(triggers, map[string]any{"type": "cpu", "metricType": "Utilization",
				"metadata": map[string]any{"value": strconv.Itoa(int(targetCPU(pool)))}})
		}
		triggers = append(triggers, map[string]any{"type": "external-push",
			"metadata": map[string]any{"scalerAddress": interceptorScaler, "interceptorRoute": deployment}})
	}
	so := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": deployment, "namespace": pool.Namespace,
			"labels": map[string]any{platformv1beta1.LabelModelPool: pool.Name}},
		"spec": map[string]any{
			"scaleTargetRef":  map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": deployment},
			"minReplicaCount": int64(floor),
			"maxReplicaCount": int64(pool.Spec.Autoscaling.MaxReplicas),
			"pollingInterval": int64(15),
			"triggers":        triggers,
		},
	}}
	so.SetGroupVersionKind(scaledObjectGVK)
	return so
}

// reconcilePoolHPA applies a Standalone pool's autoscaler when it scales (an HPA on CPU, or a KEDA
// ScaledObject on the engine's queue, or one that also scales to zero) and removes whichever is left
// from before.
func (r *ModelPoolReconciler) reconcilePoolHPA(ctx context.Context, pool *platformv1beta1.ModelPool, deployment string, external, zero bool) error {
	// external: the pool's ServingClass scales it with its own autoscaler, so the pool's HPA and
	// ScaledObject go (two autoscalers on one Deployment fight).
	scales := pool.Spec.Autoscaling.StandaloneHPA() && !external
	keda := zero || (scales && pool.Spec.Autoscaling.ScalesOnQueueDepth())
	if scales && !keda {
		if err := r.Applier.Apply(ctx, buildPoolHPA(pool, deployment), pool); err != nil {
			return fmt.Errorf("applying the pool's HorizontalPodAutoscaler: %w", err)
		}
	} else {
		stale := &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Name: deployment, Namespace: pool.Namespace}}
		if err := r.Delete(ctx, stale); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("removing the pool's HorizontalPodAutoscaler: %w", err)
		}
	}
	if keda {
		scaler := ""
		if zero {
			scaler = r.interceptorScaler()
		}
		if err := r.Applier.Apply(ctx, buildPoolScaledObject(pool, deployment, r.PrometheusAddress, scaler), pool); err != nil {
			if meta.IsNoMatchError(err) {
				return fmt.Errorf("autoscaling.metric QueueDepth and scaling to zero need KEDA, which this cluster does not serve (no ScaledObject kind): %w", err)
			}
			return fmt.Errorf("applying the pool's ScaledObject: %w", err)
		}
		return nil
	}
	stale := &unstructured.Unstructured{}
	stale.SetGroupVersionKind(scaledObjectGVK)
	stale.SetNamespace(pool.Namespace)
	stale.SetName(deployment)
	if err := r.Delete(ctx, stale); client.IgnoreNotFound(err) != nil && !meta.IsNoMatchError(err) {
		return fmt.Errorf("removing the pool's ScaledObject: %w", err)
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
