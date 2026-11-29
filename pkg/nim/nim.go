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

// Package nim renders a ModelPool on a nim ServingClass as NVIDIA's NIMService
// (apps.nvidia.com/v1alpha1, NIM Operator v3.1), built as unstructured, and reads its status. The
// NIM Operator runs it as a Deployment named after the NIMService, its pods labelled app: <name>,
// behind a Service of the same name on port 8000 that answers the OpenAI API under /v1.
package nim

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/backends/hardware"
)

// NIMServiceGVK is the NIM Operator's NIMService.
var NIMServiceGVK = schema.GroupVersionKind{Group: "apps.nvidia.com", Version: "v1alpha1", Kind: "NIMService"}

// A NIM container's CPU and memory requests: room for its server and tokenizer beside the GPU,
// and the base the pool's CPU autoscaling measures utilization against.
const (
	cpuRequest    = "2"
	memoryRequest = "8Gi"
)

// ServingPort is the NIM's OpenAI API port, the Service's port.
const ServingPort = 8000

// PodSelector selects a NIMService's pods.
func PodSelector(name string) map[string]string { return map[string]string{"app": name} }

// Endpoint is the pool's OpenAI base URL: the NIMService's Service.
func Endpoint(pool *platformv1beta1.ModelPool) string {
	return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d/v1", pool.Name, pool.Namespace, ServingPort)
}

// ImageOf is the image a pool runs: the artifact's source ref's repository and tag, pinned to the
// manifest digest onboarding verified (its status.uri, oci://<repository>@sha256:<digest>), as the
// tag "<tag>@sha256:<digest>" the NIM Operator joins to the repository with a colon.
func ImageOf(sourceRef, uri string) (repository, tag string, err error) {
	if strings.Contains(sourceRef, "@") {
		return "", "", fmt.Errorf("source ref %q names a digest: name the tag, onboarding pins the digest", sourceRef)
	}
	if i := strings.LastIndex(sourceRef, ":"); i > strings.LastIndex(sourceRef, "/") {
		repository, tag = sourceRef[:i], sourceRef[i+1:]
	} else {
		return "", "", fmt.Errorf("source ref %q names no tag", sourceRef)
	}
	pinned, ok := strings.CutPrefix(uri, "oci://")
	if !ok {
		return "", "", fmt.Errorf("artifact uri %q is not an onboarded image (oci://)", uri)
	}
	repo, digest, ok := strings.Cut(pinned, "@")
	if !ok || repo != repository || !strings.HasPrefix(digest, "sha256:") {
		return "", "", fmt.Errorf("artifact uri %q does not pin %s", uri, repository)
	}
	return repository, tag + "@" + digest, nil
}

// Placement is where and how a pool's NIM pods are scheduled beyond its GPUs: a scheduler and the
// pod labels it reads (KAI's queue).
type Placement struct {
	SchedulerName string
	Labels        map[string]string
}

// BuildNIMService is the pool's NIMService: the image, the class's Secrets and cache volume, the
// pool's GPUs (count, GPU-node toleration and model affinity, as hardware.Apply gives any pool's
// engine), its replicas, and the pool label its NetworkPolicy selects.
func BuildNIMService(pool *platformv1beta1.ModelPool, repository, tag string, class *platformv1beta1.ServingClassNIM,
	placement Placement) *unstructured.Unstructured {
	var podSpec corev1.PodSpec
	var ctr corev1.Container
	hardware.Apply(&podSpec, &ctr, pool.Spec.Hardware)

	labels := map[string]any{platformv1beta1.LabelModelPool: pool.Name}
	for k, v := range placement.Labels {
		labels[k] = v
	}
	// The NIM's model cache: the pool's storage.cache when it sets one, else the class's size and
	// StorageClass. Its replicas share the one volume (Refusal holds more than one to ReadWriteMany).
	// The operator leaves a claim's access mode empty unless told, which the API server rejects.
	pvc := map[string]any{"create": true, "size": "50Gi", "volumeAccessMode": "ReadWriteOnce"}
	if class.CacheSize != nil {
		pvc["size"] = class.CacheSize.String()
	}
	if class.StorageClassName != "" {
		pvc["storageClass"] = class.StorageClassName
	}
	if st := pool.Spec.Storage; st != nil && st.Cache != nil {
		pvc["size"] = st.Cache.Size.String()
		if st.Cache.StorageClassName != nil {
			pvc["storageClass"] = *st.Cache.StorageClassName
		}
		if st.Cache.AccessMode != "" {
			pvc["volumeAccessMode"] = st.Cache.AccessMode
		}
	}
	// A CPU request, so the pool's CPU autoscaling has a utilization to read and the pod a fair share.
	if ctr.Resources.Requests == nil {
		ctr.Resources.Requests = corev1.ResourceList{}
	}
	ctr.Resources.Requests[corev1.ResourceCPU] = resource.MustParse(cpuRequest)
	ctr.Resources.Requests[corev1.ResourceMemory] = resource.MustParse(memoryRequest)
	spec := map[string]any{
		"image": map[string]any{"repository": repository, "tag": tag, "pullPolicy": "IfNotPresent",
			"pullSecrets": []any{class.ImagePullSecretName}},
		"authSecret":        class.AuthSecretName,
		"inferencePlatform": "standalone",
		"storage":           map[string]any{"pvc": pvc},

		"expose": map[string]any{"service": map[string]any{"type": "ClusterIP", "port": int64(ServingPort)}},
		"labels": labels,
	}
	if placement.SchedulerName != "" {
		spec["schedulerName"] = placement.SchedulerName
	}
	// A KAI share (allowed only where KAI caps the pod's GPU memory: the reconciler checks) is KAI's
	// gpu-fraction annotation, and no nvidia.com/gpu request (hardware.Apply makes none).
	if a := hardware.PodAnnotations(pool.Spec.Hardware); len(a) > 0 {
		annotations := make(map[string]any, len(a))
		for k, v := range a {
			annotations[k] = v
		}
		spec["annotations"] = annotations
	}
	if len(class.Env) > 0 {
		env := make([]any, 0, len(class.Env))
		for i := range class.Env {
			m, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(&class.Env[i])
			env = append(env, m)
		}
		spec["env"] = env
	}
	// The pool's CPU autoscaling, as its Standalone HPA: the NIM Operator's own HPA when max lies
	// above min (the NIMService then takes no replica count), else a fixed count.
	a := pool.Spec.Autoscaling
	minReplicas := int64(max(a.MinReplicas, 1))
	if int64(a.MaxReplicas) > minReplicas {
		target := int64(80)
		if a.TargetCPUUtilizationPercentage != nil {
			target = int64(*a.TargetCPUUtilizationPercentage)
		}
		spec["scale"] = map[string]any{"enabled": true, "hpa": map[string]any{
			"minReplicas": minReplicas, "maxReplicas": int64(a.MaxReplicas),
			"metrics": []any{map[string]any{"type": "Resource", "resource": map[string]any{
				"name": "cpu", "target": map[string]any{"type": "Utilization", "averageUtilization": target}}}},
		}}
	} else {
		spec["replicas"] = minReplicas
	}
	toMap := func(v any) any {
		m, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(v)
		return m
	}
	spec["resources"] = toMap(&ctr.Resources)
	if len(podSpec.Tolerations) > 0 {
		tol := make([]any, 0, len(podSpec.Tolerations))
		for i := range podSpec.Tolerations {
			tol = append(tol, toMap(&podSpec.Tolerations[i]))
		}
		spec["tolerations"] = tol
	}
	if podSpec.Affinity != nil {
		spec["affinity"] = toMap(podSpec.Affinity)
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(NIMServiceGVK)
	u.SetName(pool.Name)
	u.SetNamespace(pool.Namespace)
	_ = unstructured.SetNestedField(u.Object, spec, "spec")
	return u
}

// Status is what a NIMService reports.
type Status struct {
	// Ready: its Ready condition is True. Failed: its Failed condition is.
	Ready, Failed bool
	// Model is the name the NIM serves its model under (status.model.name), which callers send.
	Model string
	// Message says why it is not Ready.
	Message string
}

// ReadStatus reads a NIMService's conditions (types Ready and Failed) and served model.
func ReadStatus(svc *unstructured.Unstructured) Status {
	var s Status
	s.Model, _, _ = unstructured.NestedString(svc.Object, "status", "model", "name")
	conds, _, _ := unstructured.NestedSlice(svc.Object, "status", "conditions")
	for _, c := range conds {
		m, _ := c.(map[string]any)
		msg, _ := m["message"].(string)
		switch {
		case m["type"] == "Ready" && m["status"] == "True":
			s.Ready = true
		case m["type"] == "Ready":
			s.Message = msg
		case m["type"] == "Failed" && m["status"] == "True":
			s.Failed, s.Message = true, msg
		}
	}
	if s.Message == "" && !s.Ready {
		state, _, _ := unstructured.NestedString(svc.Object, "status", "state")
		s.Message = "NIMService state " + state
	}
	return s
}

// Refusal says what of a pool's spec a NIM cannot serve ("" when it can): a NIM is its own engine on
// its own GPUs, so a pool on a nim class takes none of the engine's knobs. The webhook refuses these
// at admission and the reconciler reports them, for pools admitted before.
func Refusal(s *platformv1beta1.ModelPoolSpec) string {
	switch {
	case s.Serving.Mode != "Standalone":
		return "a nim class serves Standalone pools: set serving.mode Standalone"
	case s.Serving.Engine != "" && s.Serving.Engine != platformv1beta1.ServingEngineVLLM:
		return "a NIM is its own engine: drop serving.engine " + s.Serving.Engine
	case len(s.Adapters) > 0:
		return "a nim class loads no adapters: drop spec.adapters"
	case s.Quantization != "" && s.Quantization != "none":
		return "a NIM picks its own precision for its GPU: drop spec.quantization"
	case s.Serving.Disaggregation != nil:
		return "a nim class runs no prefill and decode split: drop serving.disaggregation"
	case s.Routing.Mode == platformv1beta1.RoutingModeInferencePool:
		return "a nim class is routed through the pool's Service: drop routing.mode InferencePool"
	case s.Autoscaling.ScalesOnQueueDepth():
		return "a NIM exports no queue metric this operator scales on: use autoscaling.metric CPU"
	case !hardware.Accelerated(s.Hardware):
		return "a NIM runs on a GPU: set hardware.accelerator and count"
	case mostReplicas(s) > 1 && (s.Storage == nil || s.Storage.Cache == nil || s.Storage.Cache.AccessMode != "ReadWriteMany"):
		return fmt.Sprintf("a NIM's replicas share one model cache volume, and this pool runs up to %d: "+
			"set storage.cache with accessMode ReadWriteMany, or one replica", mostReplicas(s))
	}
	return ""
}

// mostReplicas is how many NIM pods the pool can run: maxReplicas when it autoscales.
func mostReplicas(s *platformv1beta1.ModelPoolSpec) int32 {
	return max(s.Autoscaling.MinReplicas, s.Autoscaling.MaxReplicas, 1)
}
