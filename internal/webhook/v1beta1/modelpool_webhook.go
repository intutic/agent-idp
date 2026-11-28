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

package v1beta1

import (
	"context"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/backends/hardware"
	"github.com/intutic/agent-idp/pkg/nim"
)

// nolint:unused
// log is for logging in this package.
var modelpoollog = logf.Log.WithName("modelpool-resource")

// SetupModelPoolWebhookWithManager registers the webhook for ModelPool in the manager.
func SetupModelPoolWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &platformv1beta1.ModelPool{}).
		WithValidator(&ModelPoolCustomValidator{Client: mgr.GetAPIReader()}).
		Complete()
}

// TODO(user): change verbs to "verbs=create;update;delete" if you want to enable deletion validation.
// NOTE: If you want to customise the 'path', use the flags '--defaulting-path' or '--validation-path'.
// +kubebuilder:webhook:path=/validate-platform-agentidp-io-v1beta1-modelpool,mutating=false,failurePolicy=fail,sideEffects=None,groups=platform.agentidp.io,resources=modelpools,verbs=create;update,versions=v1beta1,name=vmodelpool-v1beta1.kb.io,admissionReviewVersions=v1

// ModelPoolCustomValidator enforces the cross-field rule between quantization and serving
// engine that the CRD schema's Enum markers cannot express on their own: GGUF is served by
// the ollama engine and nothing else (vLLM and SGLang serve safetensors/AWQ/GPTQ/FP8), and
// the ollama engine serves GGUF and nothing else (an Ollama library model is GGUF already, so
// `none` is accepted as "whatever the pulled model is"). The engine-vs-mode rule
// (serving.engine only with mode=Standalone) is CEL on the CRD.
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as this struct is used only for temporary operations and does not need to be deeply copied.
type ModelPoolCustomValidator struct {
	// Client is an UNCACHED reader (manager.GetAPIReader), deliberately. Admission decides
	// whether a reference resolves, and the manager's cached client can lag the API server by
	// enough to answer "not found" for an object that was created moments earlier — so
	// `kubectl apply -f policy.yaml && kubectl apply -f route.yaml` could be rejected for a
	// policy that plainly exists. Caught by CI on a loaded runner (2026-09-22); invisible
	// locally, where the cache syncs faster than the next request arrives. Validators only Get
	// and List, so the extra API round trip per admission is the whole cost.
	Client client.Reader
}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type ModelPool.
func (v *ModelPoolCustomValidator) ValidateCreate(ctx context.Context, obj *platformv1beta1.ModelPool) (admission.Warnings, error) {
	modelpoollog.Info("Validation for ModelPool upon creation", "name", obj.GetName())
	if err := validateModelPool(obj); err != nil {
		return nil, err
	}
	return v.validateClass(ctx, nil, obj)
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type ModelPool.
func (v *ModelPoolCustomValidator) ValidateUpdate(ctx context.Context, oldObj, newObj *platformv1beta1.ModelPool) (admission.Warnings, error) {
	modelpoollog.Info("Validation for ModelPool upon update", "name", newObj.GetName())
	if err := validateModelPool(newObj); err != nil {
		return nil, err
	}
	return v.validateClass(ctx, oldObj, newObj)
}

// validateClass checks what a pool's serving class decides and CEL cannot read (the class is
// another object). Only what the change touches is checked, and never for an object being deleted:
// removing a finalizer is an update, and a pool admitted before a rule existed must still be able
// to go (the ManagedAgent webhook's deadlock, managedagent_webhook.go).
func (v *ModelPoolCustomValidator) validateClass(ctx context.Context, oldPool, pool *platformv1beta1.ModelPool) (admission.Warnings, error) {
	if pool.DeletionTimestamp != nil {
		return nil, nil
	}
	adaptersChanged := oldPool == nil || !slices.Equal(oldPool.Spec.Adapters, pool.Spec.Adapters) ||
		oldPool.Spec.Serving.ClassName != pool.Spec.Serving.ClassName
	name := pool.Spec.Serving.ClassName
	if name == "" {
		if adaptersChanged && len(pool.Spec.Adapters) > 0 && pool.Spec.Serving.Mode == "Standalone" {
			return nil, denyf("spec.adapters on a Standalone pool need serving.className naming a ServingClass that loads them " +
				"(provider aibrix, aibrix.adapters: true); vLLM alone would serve only the base model")
		}
		return nil, nil
	}
	class := &platformv1beta1.ServingClass{}
	if err := v.Client.Get(ctx, client.ObjectKey{Name: name}, class); err != nil {
		if apierrors.IsNotFound(err) {
			if oldPool == nil {
				return nil, denyf("serving.className %q names no ServingClass", name)
			}
			return admission.Warnings{fmt.Sprintf("ServingClass %s does not exist: the pool waits for it", name)}, nil
		}
		return nil, err
	}
	if class.Spec.Provider == platformv1beta1.ServingProviderNIM {
		if msg := nim.Refusal(&pool.Spec); msg != "" {
			return nil, denyf("ServingClass %s runs NVIDIA NIM: %s", name, msg)
		}
	}
	a := class.Spec.AIBrix
	switch {
	case a == nil:
	case adaptersChanged && len(pool.Spec.Adapters) > 0 && !a.Adapters:
		return nil, denyf("ServingClass %s does not load adapters (aibrix.adapters): drop spec.adapters or use a class that does", name)
	case a.Autoscaler != "" && a.Autoscaler != platformv1beta1.AIBrixAutoscalerNone && pool.Spec.Autoscaling.ScalesOnQueueDepth():
		return nil, denyf("ServingClass %s scales its pools with AIBrix's %s: autoscaling.metric QueueDepth (KEDA) would fight it on the same Deployment", name, a.Autoscaler)
	}
	if !apimeta.IsStatusConditionTrue(class.Status.Conditions, "Ready") {
		return admission.Warnings{fmt.Sprintf("ServingClass %s is not Ready: the pool waits for it", name)}, nil
	}
	return nil, nil
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type ModelPool.
func (v *ModelPoolCustomValidator) ValidateDelete(_ context.Context, obj *platformv1beta1.ModelPool) (admission.Warnings, error) {
	modelpoollog.Info("Validation for ModelPool upon deletion", "name", obj.GetName())
	return nil, nil
}

func validateModelPool(pool *platformv1beta1.ModelPool) error {
	ollama := pool.Spec.Serving.Engine == platformv1beta1.ServingEngineOllama
	switch q := pool.Spec.Quantization; {
	case q == "gguf" && !ollama:
		return denyf("quantization=gguf is served by the ollama engine only (set spec.serving: {mode: Standalone, engine: ollama}); vLLM and SGLang serve safetensors/AWQ/GPTQ/FP8")
	case ollama && q != "" && q != "none" && q != "gguf":
		return denyf("the ollama engine serves GGUF models only: spec.quantization must be gguf (or none for an Ollama library model), not %s", q)
	}
	if hardware.KAIShare(pool.Spec.Hardware) && pool.Spec.Serving.Mode != "Standalone" {
		return denyf("a KAI GPU share (hardware.fractional kai) serves Standalone pools: Ray counts a worker's GPUs from its nvidia.com/gpu limit, which a shared pod has none of")
	}
	// A Standalone pool with an autoscaler runs up to maxReplicas pods, all mounting the cache.
	most := pool.Spec.Autoscaling.MinReplicas
	if pool.Spec.Serving.Mode == "Standalone" && pool.Spec.Autoscaling.StandaloneHPA() {
		most = pool.Spec.Autoscaling.MaxReplicas
	}
	if st := pool.Spec.Storage; st != nil && st.Cache != nil && st.Cache.AccessMode != "ReadWriteMany" && most > 1 {
		return denyf("a ReadWriteOnce storage.cache binds the pool to one pod, and this pool runs up to %d: use accessMode ReadWriteMany, or drop the cache so each replica syncs its own emptyDir", most)
	}
	return nil
}
