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
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/backends/vllmstandalone"
)

// A Standalone pool scales to zero behind the KEDA HTTP add-on: the model router calls the add-on's
// interceptor, which holds a request while the pool sleeps, and KEDA starts a replica for it.

// +kubebuilder:rbac:groups=http.keda.sh,resources=interceptorroutes,verbs=get;list;watch;create;update;patch;delete

// interceptorRouteGVK is the add-on's route: which requests are a pool's, and where they go.
var interceptorRouteGVK = schema.GroupVersionKind{Group: "http.keda.sh", Version: "v1beta1", Kind: "InterceptorRoute"}

const (
	// conditionScaleToZeroRouted is True while the model router calls the pool through the
	// interceptor. Only then may the pool stop: a call to its own Service would find nobody.
	conditionScaleToZeroRouted = "ScaleToZeroRouted"
	// poolHeader names the pool a request to the interceptor is for.
	poolHeader = "X-Agentidp-Pool"
	// maxPendingRequests is how many requests one interceptor holds for a sleeping pool. The
	// interceptor is every tenant's, so one pool's burst must not take its memory.
	maxPendingRequests = 100
	// wakeDeadline is how long a pool may take to wake before it stops being Serving.
	wakeDeadline = 10 * time.Minute
)

// canScaleToZero reports whether pool is a Standalone pool whose every request passes the model
// router, on one Deployment that nothing else scales.
func canScaleToZero(pool *platformv1beta1.ModelPool) bool {
	return pool.Spec.Serving.Mode == servingModeStandalone && pool.Spec.Serving.ClassName == "" &&
		!vllmstandalone.Disaggregated(pool) && !usesInferencePool(pool)
}

func (r *ModelPoolReconciler) scalesToZero(pool *platformv1beta1.ModelPool) bool {
	return r.KEDAHTTPNamespace != "" && r.LiteLLM != nil && canScaleToZero(pool) &&
		pool.Spec.Autoscaling.MinReplicas == 0 && ptr.Deref(pool.Spec.ScaleToZero, true)
}

// interceptorEndpoint and interceptorScaler are the add-on's Services, as its chart names them.
func (r *ModelPoolReconciler) interceptorEndpoint() string {
	return "http://keda-add-ons-http-interceptor-proxy." + r.KEDAHTTPNamespace + ".svc.cluster.local:8080/v1"
}

func (r *ModelPoolReconciler) interceptorScaler() string {
	return "keda-add-ons-http-external-scaler." + r.KEDAHTTPNamespace + ".svc.cluster.local:9090"
}

func poolHeaders(pool *platformv1beta1.ModelPool) map[string]string {
	return map[string]string{poolHeader: pool.Namespace + "." + pool.Name}
}

// settleInterceptorRoute records whether the router calls the pool through the interceptor, which is
// what lets the pool stop, and removes the route once the router calls the pool directly again.
func (r *ModelPoolReconciler) settleInterceptorRoute(ctx context.Context, pool *platformv1beta1.ModelPool, service string, routed, zero, registered bool) error {
	switch {
	case r.scalesToZero(pool) && routed && registered:
		setCondition(&pool.Status.Conditions, pool.Generation, conditionScaleToZeroRouted, metav1.ConditionTrue, "Routed", "")
	case r.scalesToZero(pool) && !zero:
		setCondition(&pool.Status.Conditions, pool.Generation, conditionScaleToZeroRouted, metav1.ConditionFalse, "Waiting",
			"the pool keeps a replica until the model router calls it through the KEDA HTTP add-on")
	case !r.scalesToZero(pool) && registered && apimeta.FindStatusCondition(pool.Status.Conditions, conditionScaleToZeroRouted) != nil:
		if err := r.deleteInterceptorRoute(ctx, pool, service); err != nil {
			return err
		}
		apimeta.RemoveStatusCondition(&pool.Status.Conditions, conditionScaleToZeroRouted)
	}
	return nil
}

func buildInterceptorRoute(pool *platformv1beta1.ModelPool, service string, port int32) *unstructured.Unstructured {
	headers := make([]any, 0, 1)
	for name, value := range poolHeaders(pool) {
		headers = append(headers, map[string]any{"name": name, "value": value})
	}
	route := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": service, "namespace": pool.Namespace,
			"labels": map[string]any{platformv1beta1.LabelModelPool: pool.Name}},
		"spec": map[string]any{
			"target":        map[string]any{"service": service, "port": int64(port)},
			"rules":         []any{map[string]any{"headers": headers}},
			"scalingMetric": map[string]any{"concurrency": map[string]any{"targetValue": int64(max(pool.Spec.Autoscaling.TargetQueueDepth, 1))}},
			"coldStart":     map[string]any{"maxPendingRequests": int64(maxPendingRequests)},
			// An answer that is not streamed sends its headers when it is complete.
			"timeouts": map[string]any{"responseHeader": "0s"},
		},
	}}
	route.SetGroupVersionKind(interceptorRouteGVK)
	return route
}

// applyInterceptorRoute applies pool's route and reports whether the add-on has taken it.
func (r *ModelPoolReconciler) applyInterceptorRoute(ctx context.Context, pool *platformv1beta1.ModelPool, service string, port int32) (bool, error) {
	route := buildInterceptorRoute(pool, service, port)
	if err := r.Applier.Apply(ctx, route, pool); err != nil {
		if apimeta.IsNoMatchError(err) {
			return false, fmt.Errorf("scaling a Standalone pool to zero needs the KEDA HTTP add-on, which this cluster does not serve (no InterceptorRoute kind): %w", err)
		}
		return false, fmt.Errorf("applying the pool's InterceptorRoute: %w", err)
	}
	ready, _, err := r.readBack(ctx, route, func(live *unstructured.Unstructured) (bool, string) {
		conditions, _, _ := unstructured.NestedSlice(live.Object, "status", "conditions")
		for _, c := range conditions {
			if c, ok := c.(map[string]any); ok && c["type"] == "Ready" {
				return c["status"] == "True", ""
			}
		}
		return false, ""
	})
	return ready, err
}

// deleteInterceptorRoute removes the route of a pool that keeps its replicas, once nothing calls it.
func (r *ModelPoolReconciler) deleteInterceptorRoute(ctx context.Context, pool *platformv1beta1.ModelPool, service string) error {
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(interceptorRouteGVK)
	route.SetNamespace(pool.Namespace)
	route.SetName(service)
	if err := r.Delete(ctx, route); client.IgnoreNotFound(err) != nil && !apimeta.IsNoMatchError(err) {
		return fmt.Errorf("removing the pool's InterceptorRoute: %w", err)
	}
	return nil
}

// asleep is why an engine that scales to zero has no ready replica although nothing is wrong, or ""
// when something is.
func asleep(dep *appsv1.Deployment, now time.Time) string {
	if ptr.Deref(dep.Spec.Replicas, 1) == 0 {
		return "ScaledToZero"
	}
	for _, c := range dep.Status.Conditions {
		if c.Type == appsv1.DeploymentAvailable && c.Status == corev1.ConditionFalse && now.Sub(c.LastTransitionTime.Time) > wakeDeadline {
			return ""
		}
	}
	return "Waking"
}
