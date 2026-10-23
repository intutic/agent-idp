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
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/backends/vllmstandalone"
	"github.com/intutic/agent-idp/pkg/gateway"
	"github.com/intutic/agent-idp/pkg/inference"
	"github.com/intutic/agent-idp/pkg/netpolicy"
)

// +kubebuilder:rbac:groups=inference.networking.k8s.io,resources=inferencepools,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=llm-d.ai,resources=inferenceobjectives;inferencemodelrewrites,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods;serviceaccounts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cilium.io,resources=ciliumnetworkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=delete

// A ModelPool in routing mode InferencePool is reached through the shared Gateway: an
// InferencePool over its serving pods, llm-d's endpoint picker choosing the replica per request,
// and a route only the model router can call (a per-pool key the Gateway checks). Its
// servingEndpoint, and so the router's api_base for it, is that route.

// defaultEndpointPickerImage is llm-d-router's endpoint picker (hack/versions.env LLM_D_ROUTER_VERSION).
const defaultEndpointPickerImage = "ghcr.io/llm-d/llm-d-router-endpoint-picker:v1.0.0"

// Condition and reasons of the endpoint picker path.
const (
	conditionEndpointPickerReady = "EndpointPickerReady"
	conditionInferencePoolRouted = "InferencePoolRouted"
	reasonGatewayNotConfigured   = "GatewayNotConfigured"
)

func usesInferencePool(pool *platformv1beta1.ModelPool) bool {
	return pool.Spec.Routing.Mode == platformv1beta1.RoutingModeInferencePool
}

func (r *ModelPoolReconciler) endpointPickerImage() string {
	if r.EndpointPickerImage != "" {
		return r.EndpointPickerImage
	}
	return defaultEndpointPickerImage
}

// inferencePoolOf describes pool for pkg/inference.
func (r *ModelPoolReconciler) inferencePoolOf(pool *platformv1beta1.ModelPool, port int32) inference.Pool {
	p := inference.Pool{Namespace: pool.Namespace, Name: pool.Name, PodLabels: netpolicy.ModelPoolPodLabels(pool.Name),
		TargetPort: port, Image: r.endpointPickerImage(), Disaggregated: vllmstandalone.Disaggregated(pool)}
	if e := pool.Spec.Routing.EndpointPicker; e != nil {
		p.FailureMode, p.Resources = e.FailureMode, e.Resources
	}
	return p
}

// reconcileInferencePool applies everything pool's InferencePool mode needs and returns the
// endpoint the router calls, the route key it presents, and whether the path is ready: the
// picker Ready, the InferencePool and route accepted by the Gateway, the key policy attached.
// msg says what is missing. The caller has applied the serving Deployment and Service.
func (r *ModelPoolReconciler) reconcileInferencePool(ctx context.Context, pool *platformv1beta1.ModelPool, port int32) (endpoint, key string, ready bool, msg string, err error) {
	if r.GatewayName == "" {
		return "", "", false, "routing.mode InferencePool routes through the shared Gateway, and this operator runs without one (agentgateway.enabled)", nil
	}
	p := r.inferencePoolOf(pool, port)
	ip, err := inference.BuildInferencePool(p)
	if err != nil {
		return "", "", false, "", err
	}
	cm, sa, role, binding, svc, dep := inference.BuildEPP(p)
	np := inference.BuildEPPNetworkPolicy(p, r.GatewayNamespace, r.gatewayPodLabels())
	apiServer, err := r.APIServerEgress.Build(pool.Namespace, inference.EPPName(pool.Name)+"-apiserver", map[string]string{inference.LabelEndpointPicker: pool.Name})
	if err != nil {
		return "", "", false, "", err
	}
	canary, err := r.servingCanary(ctx, pool)
	if err != nil {
		return "", "", false, "", err
	}
	route, err := inference.BuildRoute(r.GatewayName, r.GatewayNamespace, pool.Namespace, pool.Name, canary)
	if err != nil {
		return "", "", false, "", err
	}
	policy, err := inference.BuildAuthPolicy(pool.Namespace, pool.Name)
	if err != nil {
		return "", "", false, "", err
	}
	if key, err = r.ensureRouteKey(ctx, pool); err != nil {
		return "", "", false, "", err
	}
	for _, obj := range []client.Object{cm, sa, role, binding, svc, dep, np, apiServer, ip, policy, route} {
		if err := r.Applier.Apply(ctx, obj, pool); err != nil {
			return "", "", false, "", fmt.Errorf("applying %s %s: %w", obj.GetObjectKind().GroupVersionKind().Kind, obj.GetName(), err)
		}
	}
	pool.Status.InferencePool = ip.GetName()
	endpoint = inference.Endpoint(r.GatewayName, r.GatewayNamespace, pool.Namespace, pool.Name)

	live := &appsv1.Deployment{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(dep), live); err != nil {
		return endpoint, key, false, "", client.IgnoreNotFound(err)
	}
	if live.Status.ReadyReplicas == 0 {
		setCondition(&pool.Status.Conditions, pool.Generation, conditionEndpointPickerReady, metav1.ConditionFalse, "NotReady", "endpoint picker "+dep.Name+" is not Ready")
		return endpoint, key, false, "the endpoint picker is not Ready", nil
	}
	setCondition(&pool.Status.Conditions, pool.Generation, conditionEndpointPickerReady, metav1.ConditionTrue, "Ready", "")
	if ok, m, err := r.readBack(ctx, ip, inference.PoolAccepted); err != nil || !ok {
		return endpoint, key, false, "InferencePool " + m, err
	}
	if ok, m, err := r.readBack(ctx, route, gateway.RouteAccepted); err != nil || !ok {
		return endpoint, key, false, "route " + m, err
	}
	if ok, m, err := r.readBack(ctx, policy, gateway.PolicyAttached); err != nil || !ok {
		return endpoint, key, false, "route key policy " + m, err
	}
	return endpoint, key, true, "", nil
}

func (r *ModelPoolReconciler) readBack(ctx context.Context, obj *unstructured.Unstructured, check func(*unstructured.Unstructured) (bool, string)) (bool, string, error) {
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(obj.GroupVersionKind())
	if err := r.Get(ctx, client.ObjectKeyFromObject(obj), live); err != nil {
		return false, "", fmt.Errorf("reading back %s %s: %w", obj.GetKind(), obj.GetName(), err)
	}
	ok, msg := check(live)
	return ok, msg, nil
}

// gatewayPodLabels select the shared Gateway's proxy pods (agentgateway's deployer labels them).
func (r *ModelPoolReconciler) gatewayPodLabels() map[string]string {
	return map[string]string{gateway.PodLabelGatewayName: r.GatewayName}
}

// ensureRouteKey returns pool's route key, minting it once into an owned Secret the Gateway's
// API-key policy reads (inference.APIKeySecretKey) and the router presents.
func (r *ModelPoolReconciler) ensureRouteKey(ctx context.Context, pool *platformv1beta1.ModelPool) (string, error) {
	secret := &corev1.Secret{}
	key := client.ObjectKey{Namespace: pool.Namespace, Name: inference.APIKeySecretName(pool.Name)}
	err := r.Get(ctx, key, secret)
	if err == nil && len(secret.Data[inference.APIKeySecretKey]) > 0 {
		return string(secret.Data[inference.APIKeySecretKey]), nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return "", err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	value := "sk-pool-" + hex.EncodeToString(raw)
	secret = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
		StringData: map[string]string{inference.APIKeySecretKey: value}}
	if err := controllerutil.SetControllerReference(pool, secret, r.Scheme); err != nil {
		return "", err
	}
	if err := r.Create(ctx, secret); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return "", fmt.Errorf("route key Secret %s appeared concurrently; retrying", key)
		}
		return "", err
	}
	return value, nil
}

// servingCanary is the canary pool's share of pool's route: the one pool in the namespace whose
// routing.canaryOf names pool and which is Serving. More than one is a conflict the route ignores
// (status says so); none, or one not Serving yet, routes everything to pool.
func (r *ModelPoolReconciler) servingCanary(ctx context.Context, pool *platformv1beta1.ModelPool) (*inference.Canary, error) {
	list := &platformv1beta1.ModelPoolList{}
	if err := r.List(ctx, list, client.InNamespace(pool.Namespace)); err != nil {
		return nil, err
	}
	var canaries []platformv1beta1.ModelPool
	for _, c := range list.Items {
		if c.Spec.Routing.CanaryOf != nil && c.Spec.Routing.CanaryOf.ModelPoolRef == pool.Name &&
			c.Name != pool.Name && usesInferencePool(&c) && c.DeletionTimestamp.IsZero() {
			canaries = append(canaries, c)
		}
	}
	switch {
	case len(canaries) > 1:
		setCondition(&pool.Status.Conditions, pool.Generation, "CanaryRouted", metav1.ConditionFalse, "CanaryConflict",
			fmt.Sprintf("%d pools name this one in routing.canaryOf; a pool has one canary at a time", len(canaries)))
		return nil, nil
	case len(canaries) == 0:
		meta.RemoveStatusCondition(&pool.Status.Conditions, "CanaryRouted")
		return nil, nil
	}
	c := canaries[0]
	if !conditionTrue(c.Status.Conditions, platformv1beta1.ConditionServing) {
		setCondition(&pool.Status.Conditions, pool.Generation, "CanaryRouted", metav1.ConditionFalse, "CanaryNotServing", "ModelPool "+c.Name+" is not Serving yet")
		return nil, nil
	}
	weight := c.Spec.Routing.CanaryOf.WeightPercent
	setCondition(&pool.Status.Conditions, pool.Generation, "CanaryRouted", metav1.ConditionTrue, "Weighted",
		fmt.Sprintf("%d%% of requests go to ModelPool %s", weight, c.Name))
	return &inference.Canary{Name: inference.InferencePoolName(c.Name), WeightPercent: weight}, nil
}

// canaryAliases are the extra model names pool serves as a canary: its primary's.
func (r *ModelPoolReconciler) canaryAliases(ctx context.Context, pool *platformv1beta1.ModelPool) ([]string, error) {
	c := pool.Spec.Routing.CanaryOf
	if c == nil {
		return nil, nil
	}
	primary := &platformv1beta1.ModelPool{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: pool.Namespace, Name: c.ModelPoolRef}, primary); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if primary.Spec.BaseModel == pool.Spec.BaseModel {
		return nil, nil
	}
	return []string{primary.Spec.BaseModel}, nil
}

// cleanupInferencePool removes what InferencePool mode created, for a pool back on its Service.
func (r *ModelPoolReconciler) cleanupInferencePool(ctx context.Context, pool *platformv1beta1.ModelPool) error {
	if pool.Status.InferencePool == "" {
		return nil
	}
	ns, epp := pool.Namespace, inference.EPPName(pool.Name)
	objs := []client.Object{
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: epp, Namespace: ns}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: epp, Namespace: ns}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: epp, Namespace: ns}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: epp, Namespace: ns}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: epp, Namespace: ns}},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: epp, Namespace: ns}},
		&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: epp, Namespace: ns}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: inference.APIKeySecretName(pool.Name), Namespace: ns}},
	}
	for _, u := range []struct {
		gvk  schema.GroupVersionKind
		name string
	}{
		{inference.InferencePoolGVK, inference.InferencePoolName(pool.Name)},
		{gateway.HTTPRouteGVK, inference.RouteName(pool.Name)},
		{gateway.AgentgatewayPolicyGVK, inference.AuthPolicyName(pool.Name)},
	} {
		o := &unstructured.Unstructured{}
		o.SetGroupVersionKind(u.gvk)
		o.SetNamespace(ns)
		o.SetName(u.name)
		objs = append(objs, o)
	}
	if apiServer, err := r.APIServerEgress.Build(ns, epp+"-apiserver", nil); err == nil {
		objs = append(objs, apiServer)
	}
	for _, o := range objs {
		if err := r.Delete(ctx, o); client.IgnoreNotFound(err) != nil && !meta.IsNoMatchError(err) {
			return fmt.Errorf("removing %s %s: %w", o.GetObjectKind().GroupVersionKind().Kind, o.GetName(), err)
		}
	}
	if err := r.deleteObjectives(ctx, pool, nil); err != nil {
		return err
	}
	pool.Status.InferencePool = ""
	meta.RemoveStatusCondition(&pool.Status.Conditions, conditionEndpointPickerReady)
	meta.RemoveStatusCondition(&pool.Status.Conditions, "CanaryRouted")
	return nil
}

// primaryOfCanary maps a pool event to the pool its routing.canaryOf names, whose route splits
// traffic with it.
func primaryOfCanary() handler.MapFunc {
	return func(_ context.Context, obj client.Object) []reconcile.Request {
		pool, ok := obj.(*platformv1beta1.ModelPool)
		if !ok || pool.Spec.Routing.CanaryOf == nil {
			return nil
		}
		return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: pool.Namespace, Name: pool.Spec.Routing.CanaryOf.ModelPoolRef}}}
	}
}

// inferencePoolRequeue is how often a pool waiting on the Gateway is looked at again.
const inferencePoolRequeue = 10 * time.Second
