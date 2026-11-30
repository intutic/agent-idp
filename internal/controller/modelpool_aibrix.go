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
	"fmt"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/aibrix"
	"github.com/intutic/agent-idp/pkg/backends/modelsync"
	"github.com/intutic/agent-idp/pkg/backends/vllmstandalone"
	"github.com/intutic/agent-idp/pkg/litellm"
)

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=servingclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=model.aibrix.ai,resources=modeladapters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=autoscaling.aibrix.ai,resources=podautoscalers,verbs=get;list;watch;create;update;patch;delete

// conditionServingClassReady says whether a pool's serving class (spec.serving.className) serves
// it; a pool without a class has none, except to say its adapters are not served.
const conditionServingClassReady = "ServingClassReady"

// defaultAIBrixRuntimeImage is AIBrix's runtime sidecar at AIBRIX_VERSION (hack/versions.env).
const defaultAIBrixRuntimeImage = "aibrix/runtime:v0.8.0"

// maxLoRAs is how many adapters vLLM holds at once on a class-served pool.
const maxLoRAs = 8

// poolClass is how a pool is served by its class, resolved once per reconcile.
type poolClass struct {
	class *platformv1beta1.ServingClass
	// adapters: the class serves the pool's spec.adapters; autoscaler: an AIBrix strategy, or "".
	adapters   bool
	autoscaler string
	// kvCache: the class's KV cache offloading, or nil.
	kvCache *platformv1beta1.ServingClassAIBrixKVCache
}

// servingClass resolves pool's class, or reports in ServingClassReady why it does not serve the
// pool (ok false: the pool waits, serving nothing it cannot honour).
func (r *ModelPoolReconciler) servingClass(ctx context.Context, pool *platformv1beta1.ModelPool) (poolClass, bool, error) {
	name := pool.Spec.Serving.ClassName
	if name == "" {
		if len(pool.Spec.Adapters) > 0 && pool.Spec.Serving.Mode == servingModeStandalone {
			setCondition(&pool.Status.Conditions, pool.Generation, conditionServingClassReady, metav1.ConditionFalse, "AdaptersUnsupported",
				"spec.adapters are not served on a Standalone pool without a ServingClass whose provider loads them (aibrix with adapters: true); the pool serves its base model")
		} else {
			apimeta.RemoveStatusCondition(&pool.Status.Conditions, conditionServingClassReady)
		}
		return poolClass{}, true, nil
	}
	class := &platformv1beta1.ServingClass{}
	if err := r.Get(ctx, client.ObjectKey{Name: name}, class); err != nil {
		if apierrors.IsNotFound(err) {
			setCondition(&pool.Status.Conditions, pool.Generation, conditionServingClassReady, metav1.ConditionFalse, "ServingClassNotFound",
				"ServingClass "+name+" does not exist")
			return poolClass{}, false, nil
		}
		return poolClass{}, false, err
	}
	if !conditionTrue(class.Status.Conditions, "Ready") {
		setCondition(&pool.Status.Conditions, pool.Generation, conditionServingClassReady, metav1.ConditionFalse, "ServingClassNotReady",
			"ServingClass "+name+" is not Ready: "+conditionMessage(class.Status.Conditions, "Ready"))
		return poolClass{}, false, nil
	}
	pc := poolClass{class: class}
	if a := class.Spec.AIBrix; a != nil {
		pc.adapters = a.Adapters
		if a.Autoscaler != "" && a.Autoscaler != platformv1beta1.AIBrixAutoscalerNone {
			pc.autoscaler = a.Autoscaler
		}
		pc.kvCache = a.KVCache
	}
	switch {
	case len(pool.Spec.Adapters) > 0 && !pc.adapters:
		setCondition(&pool.Status.Conditions, pool.Generation, conditionServingClassReady, metav1.ConditionFalse, "AdaptersUnsupported",
			"ServingClass "+name+" does not serve adapters (aibrix.adapters); the pool serves its base model")
	case pc.autoscaler != "" && pool.Spec.Autoscaling.ScalesOnQueueDepth():
		setCondition(&pool.Status.Conditions, pool.Generation, conditionServingClassReady, metav1.ConditionFalse, "AutoscalerConflict",
			"ServingClass "+name+" scales the pool with AIBrix's "+pc.autoscaler+"; autoscaling.metric QueueDepth (KEDA) would fight it")
		return poolClass{}, false, nil
	default:
		setCondition(&pool.Status.Conditions, pool.Generation, conditionServingClassReady, metav1.ConditionTrue, "Served", "")
	}
	return pc, true, nil
}

func conditionMessage(conditions []metav1.Condition, t string) string {
	if c := apimeta.FindStatusCondition(conditions, t); c != nil {
		return c.Message
	}
	return ""
}

// adapterName is the ModelAdapter (and the name vLLM serves it under) of a pool's adapter: unique
// in the namespace, as two pools may name the same adapter.
func adapterName(pool *platformv1beta1.ModelPool, adapter string) string {
	return pool.Name + "-" + adapter
}

// wireClass edits pool's Deployment for its class: AIBrix's adapter wiring when it serves
// adapters, and no fixed replica count under an AIBrix autoscaler.
func (r *ModelPoolReconciler) wireClass(pool *platformv1beta1.ModelPool, pc poolClass, dep *appsv1.Deployment) {
	if pc.adapters && len(pool.Spec.Adapters) > 0 {
		image := r.AIBrixRuntimeImage
		if image == "" {
			image = defaultAIBrixRuntimeImage
		}
		aibrix.ServeAdapters(dep, vllmstandalone.ContainerName, pool.Name, image, maxLoRAs,
			aibrix.Store{Endpoint: r.ModelStoreEndpoint, Region: r.modelStoreRegion(), Secret: modelsync.CredentialsSecretName})
	}
	if pc.autoscaler != "" {
		dep.Spec.Replicas = nil // the PodAutoscaler owns it
	}
	if kv := pc.kvCache; kv != nil {
		aibrix.OffloadKVCache(dep, vllmstandalone.ContainerName, aibrixKVCache(pool, kv))
	}
}

// kvCacheClaim is a pool's shared KV cache claim, one per pool.
func kvCacheClaim(pool *platformv1beta1.ModelPool) string { return pool.Name + "-kvcache" }

// aibrixKVCache is a class's KV cache settings for pool's engines.
func aibrixKVCache(pool *platformv1beta1.ModelPool, kv *platformv1beta1.ServingClassAIBrixKVCache) aibrix.KVCache {
	out := aibrix.KVCache{EngineImage: kv.EngineImage, HostMemoryGiB: kv.HostMemoryGiB}
	if s := kv.Shared; s != nil {
		out.Shared = &aibrix.SharedKVCache{ClaimName: kvCacheClaim(pool), Ingestion: cmp.Or(s.Ingestion, "Hot")}
	}
	return out
}

// reconcileClassObjects applies the pool's ModelAdapters and PodAutoscaler and removes the ones it
// no longer wants. It answers the adapters loaded on at least one replica.
func (r *ModelPoolReconciler) reconcileClassObjects(ctx context.Context, pool *platformv1beta1.ModelPool, pc poolClass,
	deployment string) ([]string, error) {
	want := map[string]bool{}
	var loaded []string
	if pc.adapters {
		for _, a := range pool.Spec.Adapters {
			url, ready, err := r.adapterArtifact(ctx, pool, a)
			if err != nil {
				return nil, err
			}
			if !ready {
				continue
			}
			name := adapterName(pool, a.Name)
			want[name] = true
			ma := aibrix.BuildModelAdapter(pool.Namespace, pool.Name, aibrix.Adapter{Name: name, ArtifactURL: url})
			if err := r.Applier.Apply(ctx, ma, pool); err != nil {
				return nil, fmt.Errorf("applying ModelAdapter %s: %w", name, err)
			}
			live := &unstructured.Unstructured{}
			live.SetGroupVersionKind(aibrix.ModelAdapterGVK)
			if err := r.Get(ctx, client.ObjectKey{Namespace: pool.Namespace, Name: name}, live); err == nil && aibrix.LoadedOn(live) {
				loaded = append(loaded, a.Name)
			}
		}
	}
	if err := r.pruneAdapters(ctx, pool, want); err != nil {
		return nil, err
	}
	if err := r.reconcileKVCacheClaim(ctx, pool, pc); err != nil {
		return nil, err
	}
	pa := &unstructured.Unstructured{}
	pa.SetGroupVersionKind(aibrix.PodAutoscalerGVK)
	pa.SetNamespace(pool.Namespace)
	pa.SetName(deployment)
	if pc.autoscaler != "" {
		floor := pool.Spec.Autoscaling.StandaloneReplicas()
		ceiling := max(pool.Spec.Autoscaling.MaxReplicas, floor)
		pa = aibrix.BuildPodAutoscaler(pool.Namespace, deployment, deployment, pc.autoscaler, floor, ceiling)
		if err := r.handOffReplicas(ctx, pool.Namespace, deployment); err != nil {
			return nil, err
		}
		if err := r.Applier.Apply(ctx, pa, pool); err != nil {
			return nil, fmt.Errorf("applying PodAutoscaler: %w", err)
		}
	} else if ok, err := r.aibrixServed(aibrix.PodAutoscalerGVK); err != nil {
		return nil, err
	} else if ok {
		// A class edited back to autoscaler None (or a pool that never had one): no PodAutoscaler.
		if err := r.Delete(ctx, pa); err != nil && !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("deleting the PodAutoscaler the class no longer asks for: %w", err)
		}
	}
	return loaded, nil
}

// reconcileKVCacheClaim applies the pool's shared KV cache claim when its class has a shared
// cache, and removes it when the class no longer does. The pool owns it.
func (r *ModelPoolReconciler) reconcileKVCacheClaim(ctx context.Context, pool *platformv1beta1.ModelPool, pc poolClass) error {
	if kv := pc.kvCache; kv != nil && kv.Shared != nil {
		s := kv.Shared
		pvc := aibrix.BuildSharedKVCacheClaim(pool.Namespace, kvCacheClaim(pool), s.Size, s.StorageClassName, cmp.Or(s.AccessMode, "ReadWriteMany"))
		if err := r.Applier.Apply(ctx, pvc, pool); err != nil {
			return fmt.Errorf("applying the pool's shared KV cache claim: %w", err)
		}
		return nil
	}
	old := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: pool.Namespace, Name: kvCacheClaim(pool)}}
	if err := r.Get(ctx, client.ObjectKeyFromObject(old), old); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(old, pool) {
		return nil // not the operator's: leave it
	}
	if err := r.Delete(ctx, old); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting the shared KV cache claim the class no longer asks for: %w", err)
	}
	return nil
}

// adapterArtifact is adapter's artifact URL for AIBrix's runtime (a directory, so with a trailing
// slash), once its ModelArtifact is Verified and LicenseApproved, as the base model's must be.
func (r *ModelPoolReconciler) adapterArtifact(ctx context.Context, pool *platformv1beta1.ModelPool,
	adapter platformv1beta1.ModelPoolAdapter) (string, bool, error) {
	art := &platformv1beta1.ModelArtifact{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: pool.Namespace, Name: adapter.ArtifactRef}, art); err != nil {
		if apierrors.IsNotFound(err) {
			return "", false, nil
		}
		return "", false, err
	}
	if !conditionTrue(art.Status.Conditions, platformv1beta1.ConditionVerified) ||
		!conditionTrue(art.Status.Conditions, platformv1beta1.ConditionLicenseApproved) || art.Status.URI == "" {
		return "", false, nil
	}
	return strings.TrimSuffix(art.Status.URI, "/") + "/", true, nil
}

// pruneAdapters deletes pool's ModelAdapters not in want (AIBrix unloads them).
func (r *ModelPoolReconciler) pruneAdapters(ctx context.Context, pool *platformv1beta1.ModelPool, want map[string]bool) error {
	if ok, err := r.aibrixServed(aibrix.ModelAdapterGVK); err != nil || !ok {
		return err
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(aibrix.ModelAdapterGVK.GroupVersion().WithKind("ModelAdapterList"))
	if err := r.List(ctx, list, client.InNamespace(pool.Namespace)); err != nil {
		return err
	}
	for i := range list.Items {
		ma := &list.Items[i]
		base, _, _ := unstructured.NestedString(ma.Object, "spec", "baseModel")
		if base != pool.Name || want[ma.GetName()] || !metav1.IsControlledBy(ma, pool) {
			continue
		}
		if err := r.Delete(ctx, ma); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("deleting ModelAdapter %s: %w", ma.GetName(), err)
		}
	}
	return nil
}

// aibrixServed reports whether an AIBrix API is served here.
func (r *ModelPoolReconciler) aibrixServed(gvk schema.GroupVersionKind) (bool, error) {
	if _, err := r.RESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
		if apimeta.IsNoMatchError(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// registerAdapters routes each loaded adapter as its own router model,
// pool-<namespace>-<pool>-lora-<adapter>, to AIBrix's per-adapter Service, which lists only the
// replicas that loaded it; it deregisters adapters no longer loaded. status.loadedAdapters is the
// registered set.
func (r *ModelPoolReconciler) registerAdapters(ctx context.Context, pool *platformv1beta1.ModelPool, loaded []string) error {
	if r.LiteLLM == nil {
		pool.Status.LoadedAdapters = loaded
		return nil
	}
	for _, a := range loaded {
		name := litellm.PoolAdapterModelName(pool.Namespace, pool.Name, a)
		served := adapterName(pool, a)
		if err := r.LiteLLM.EnsureModel(ctx, litellm.ModelSpec{
			Name: name, ID: name, UpstreamModel: "openai/" + served, APIKey: poolUpstreamAPIKey,
			APIBase: fmt.Sprintf("http://%s.%s.svc.cluster.local:%d/v1", served, pool.Namespace, vllmstandalone.ServingPort),
			Info:    map[string]string{"agentidp_pool": pool.Namespace + "/" + pool.Name, "agentidp_adapter": a},
		}); err != nil {
			return fmt.Errorf("registering adapter %q in the model router: %w", a, err)
		}
	}
	if err := r.deregisterAdapters(ctx, pool, loaded); err != nil {
		return err
	}
	pool.Status.LoadedAdapters = loaded
	return nil
}

// deregisterAdapters removes the router models of the registered adapters not in keep.
func (r *ModelPoolReconciler) deregisterAdapters(ctx context.Context, pool *platformv1beta1.ModelPool, keep []string) error {
	if r.LiteLLM == nil {
		return nil
	}
	for _, a := range pool.Status.LoadedAdapters {
		if slices.Contains(keep, a) {
			continue
		}
		if err := r.LiteLLM.DeleteModel(ctx, litellm.PoolAdapterModelName(pool.Namespace, pool.Name, a)); err != nil {
			return fmt.Errorf("deregistering adapter %q from the model router: %w", a, err)
		}
	}
	return nil
}

// poolsOfClass enqueues the pools that name a ServingClass.
func (r *ModelPoolReconciler) poolsOfClass(ctx context.Context, obj client.Object) []reconcile.Request {
	pools := &platformv1beta1.ModelPoolList{}
	if err := r.List(ctx, pools); err != nil {
		return nil
	}
	var out []reconcile.Request
	for _, p := range pools.Items {
		if p.Spec.Serving.ClassName == obj.GetName() {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&p)})
		}
	}
	return out
}
