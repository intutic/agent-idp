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

// Package aibrix renders the AIBrix objects a ModelPool on an aibrix ServingClass is served with:
// a ModelAdapter per LoRA adapter (model.aibrix.ai/v1alpha1) and a PodAutoscaler
// (autoscaling.aibrix.ai/v1alpha1), from AIBrix's v0.8.0 CRDs (test/crds/external). The objects
// are unstructured: AIBrix's Go module is not a dependency of this one.
package aibrix

import (
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
)

var (
	// ModelAdapterGVK is AIBrix's LoRA adapter, loaded onto the pods its podSelector selects.
	ModelAdapterGVK = schema.GroupVersionKind{Group: "model.aibrix.ai", Version: "v1alpha1", Kind: "ModelAdapter"}
	// PodAutoscalerGVK is AIBrix's autoscaler of a Deployment.
	PodAutoscalerGVK = schema.GroupVersionKind{Group: "autoscaling.aibrix.ai", Version: "v1alpha1", Kind: "PodAutoscaler"}
)

// ModelNameLabel is the label AIBrix's controllers select a base model's pods by.
const ModelNameLabel = "model.aibrix.ai/name"

// Adapter is one LoRA adapter to load.
type Adapter struct {
	// Name is the ModelAdapter's name, and the name vLLM serves the adapter under.
	Name string
	// ArtifactURL is where AIBrix's runtime downloads it (s3://, gs://, huggingface://).
	ArtifactURL string
	// CredentialsSecret holds the store's keys, for an s3:// artifact.
	CredentialsSecret string
}

// BuildModelAdapter is adapter as a ModelAdapter in namespace, loaded onto the pods whose
// ModelNameLabel is baseModel.
func BuildModelAdapter(namespace, baseModel string, adapter Adapter) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(ModelAdapterGVK)
	u.SetNamespace(namespace)
	u.SetName(adapter.Name)
	u.SetLabels(map[string]string{ModelNameLabel: adapter.Name})
	spec := map[string]any{
		"baseModel":   baseModel,
		"artifactURL": adapter.ArtifactURL,
		"podSelector": map[string]any{"matchLabels": map[string]any{ModelNameLabel: baseModel}},
		"replicas":    int64(1),
	}
	if adapter.CredentialsSecret != "" {
		spec["credentialsSecretRef"] = map[string]any{"name": adapter.CredentialsSecret}
	}
	u.Object["spec"] = spec
	return u
}

// LoadedOn reports whether a ModelAdapter's status says it is loaded on at least one pod.
func LoadedOn(u *unstructured.Unstructured) bool {
	instances, _, _ := unstructured.NestedStringSlice(u.Object, "status", "instances")
	return len(instances) > 0
}

// BuildPodAutoscaler scales Deployment deployment in namespace between min and max replicas with
// strategy (HPA, KPA or APA), on vLLM's running requests per pod.
func BuildPodAutoscaler(namespace, name, deployment, strategy string, minReplicas, maxReplicas int32) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(PodAutoscalerGVK)
	u.SetNamespace(namespace)
	u.SetName(name)
	u.Object["spec"] = map[string]any{
		"scaleTargetRef":  map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": deployment},
		"minReplicas":     int64(minReplicas),
		"maxReplicas":     int64(maxReplicas),
		"scalingStrategy": strategy,
		"metricsSources": []any{map[string]any{
			"metricSourceType": "pod", "protocolType": "http", "port": "8000", "path": "/metrics",
			"targetMetric": "vllm:num_requests_running", "targetValue": "40",
		}},
	}
	return u
}

// AIBrix's runtime sidecar and the pod wiring its controllers look for (AIBrix v0.8.0,
// pkg/webhook/sidecar_injection.go and docs/.../lora-dynamic-loading.rst).
const (
	// RuntimeContainerName is the sidecar's name; AIBrix's adapter controller detects it by name.
	RuntimeContainerName = "aibrix-runtime"
	// RuntimePort is the sidecar's API, which downloads an adapter and loads it into vLLM.
	RuntimePort = 8080
	// AdapterEnabledLabel marks a pod AIBrix may load adapters onto.
	AdapterEnabledLabel = "adapter.model.aibrix.ai/enabled"
	adapterVolume       = "adapter-storage"
	adapterMountPath    = "/tmp/aibrix/adapters"
)

// Store is the object store adapters are downloaded from: the runtime's boto3 reads its endpoint
// and keys from the environment (AWS_ENDPOINT_URL_S3, AWS_ACCESS_KEY_ID, ...), as AIBrix's own
// credentials payload carries no endpoint.
type Store struct {
	// Endpoint is the S3 endpoint; empty is AWS S3.
	Endpoint, Region string
	// Secret holds keys accessKeyId and secretAccessKey.
	Secret string
}

// ServeAdapters wires a vLLM Deployment for AIBrix's adapters: the pods carry AIBrix's labels
// (the selector is untouched), vLLM may load adapters at run time, and the runtime sidecar
// (runtimeImage) shares a volume with vLLM to download them into, from store. engine is the vLLM
// container.
func ServeAdapters(dep *appsv1.Deployment, engine, baseModel, runtimeImage string, maxLoRAs int, store Store) {
	tmpl := &dep.Spec.Template
	if tmpl.Labels == nil {
		tmpl.Labels = map[string]string{}
	}
	tmpl.Labels[ModelNameLabel] = baseModel
	tmpl.Labels[AdapterEnabledLabel] = "true"
	mount := corev1.VolumeMount{Name: adapterVolume, MountPath: adapterMountPath}
	for i := range tmpl.Spec.Containers {
		c := &tmpl.Spec.Containers[i]
		if c.Name != engine {
			continue
		}
		c.Args = append(c.Args, "--enable-lora", "--max-loras", strconv.Itoa(maxLoRAs))
		c.Env = append(c.Env, corev1.EnvVar{Name: "VLLM_ALLOW_RUNTIME_LORA_UPDATING", Value: "True"})
		c.VolumeMounts = append(c.VolumeMounts, mount)
	}
	tmpl.Spec.Volumes = append(tmpl.Spec.Volumes, corev1.Volume{Name: adapterVolume,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	probe := func(path string, delay int32) *corev1.Probe {
		return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
			Path: path, Port: intstr.FromInt32(RuntimePort)}}, InitialDelaySeconds: delay, PeriodSeconds: 10}
	}
	tmpl.Spec.Containers = append(tmpl.Spec.Containers, corev1.Container{
		Name: RuntimeContainerName, Image: runtimeImage,
		Command:        []string{"aibrix_runtime", "--port", strconv.Itoa(RuntimePort)},
		Env:            runtimeEnv(store),
		Ports:          []corev1.ContainerPort{{Name: "aibrix-runtime", ContainerPort: RuntimePort}},
		VolumeMounts:   []corev1.VolumeMount{mount},
		LivenessProbe:  probe("/healthz", 3),
		ReadinessProbe: probe("/ready", 5),
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("512Mi")},
		},
	})
}

func runtimeEnv(store Store) []corev1.EnvVar {
	env := []corev1.EnvVar{{Name: "INFERENCE_ENGINE", Value: "vllm"},
		{Name: "INFERENCE_ENGINE_ENDPOINT", Value: "http://localhost:8000"}}
	if store.Endpoint != "" {
		env = append(env, corev1.EnvVar{Name: "AWS_ENDPOINT_URL_S3", Value: store.Endpoint})
	}
	if store.Region != "" {
		env = append(env, corev1.EnvVar{Name: "AWS_DEFAULT_REGION", Value: store.Region})
	}
	if store.Secret != "" {
		key := func(name, k string) corev1.EnvVar {
			return corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: store.Secret}, Key: k}}}
		}
		env = append(env, key("AWS_ACCESS_KEY_ID", "accessKeyId"), key("AWS_SECRET_ACCESS_KEY", "secretAccessKey"))
	}
	return env
}
