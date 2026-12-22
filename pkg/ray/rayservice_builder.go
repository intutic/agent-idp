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

package ray

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/backends/hardware"
	"github.com/intutic/agent-idp/pkg/backends/modelsync"
	"github.com/intutic/agent-idp/pkg/kai"
	"github.com/intutic/agent-idp/pkg/ray/serveconfig"
	"k8s.io/utils/ptr"
)

// gpuResourceName is the standard NVIDIA device-plugin resource key GPU requests/limits
// are expressed under; the worker's GPU-node toleration and model affinity come from
// pkg/backends/hardware, as the Standalone engines' do.
const gpuResourceName = "nvidia.com/gpu"

// headContainerName/workerContainerName name the one container each pod template carries.
const (
	headContainerName   = "ray-head"
	workerContainerName = "ray-worker"
	workerGroupName     = "worker"
)

// ServingPort is the port Ray Serve's OpenAI-compatible application listens on (the
// <pool>-serve-svc Service KubeRay creates), the one a pool's NetworkPolicy admits the router on.
const ServingPort int32 = 8000

// DashboardPort is the head's dashboard, through which KubeRay submits the Serve application and
// reads its status.
const DashboardPort int32 = 8265

// Fixed resource requests/limits for the head pod (a small, constant floor cost — see
// headGroupSpec's doc) and the worker pod's non-accelerator resources.
const (
	headCPU = "1"
	// headMemory: 2Gi was the original "small, constant floor cost" estimate for a
	// proxy-only head pod, but that undercounts Ray Serve LLM specifically — building the
	// serve application graph (importing vllm/torch/transformers to construct the
	// deployment, before any GPU work or model loading happens) alone uses ~0.7-0.8GB on
	// top of Ray's own ~1.1-1.2GB baseline daemon overhead, tipping a 2Gi limit into an
	// infinite OOM-kill/retry loop on `build_serve_application` — reproduced live on a
	// real GKE+T4 RayService (M12). 6Gi verified live to clear this headroom.
	headMemory   = "6Gi"
	workerCPU    = "2"
	workerMemory = "8Gi"
)

// Options carries the image/version choices BuildRayService doesn't derive from the
// ModelPool itself — deployment-environment concerns threaded in by the caller
// (ModelPoolReconciler), the same DI pattern as SandboxReconciler.GuardianImage.
type Options struct {
	// Image is the Ray+vLLM+Serve-LLM container image for both head and worker pods.
	Image string
	// RayVersion is rayClusterConfig.rayVersion (must match the Ray version baked into
	// Image — KubeRay does not verify this itself).
	RayVersion string
	// ModelStoreEndpoint is the platform's S3 object store (the chart's objectStore; empty = AWS
	// S3), where an onboarded artifact's s3:// model source and any LoRA registry live, and
	// ModelStoreRegion its region.
	ModelStoreEndpoint string
	ModelStoreRegion   string
	// VolcanoQueue names the Volcano scheduling.volcano.sh Queue this RayService's worker
	// group gang-schedules through (M12e). Empty when Volcano isn't installed/enabled —
	// see charts/agent-idp/README.md's Kueue/Volcano section. No ray.io/scheduler-name
	// label is needed alongside this (KubeRay has selected the batch scheduler at the
	// operator level, via its own batchScheduler.name=volcano Helm value, since v1.3) —
	// only the queue-name label is this adapter's concern.
	VolcanoQueue string
	// KAIQueue names the KAI Scheduler Queue the RayService's cluster gang-schedules through, when
	// KubeRay runs batchScheduler.name=kai-scheduler (M66): KubeRay copies the label onto every Ray
	// pod, and KAI makes the cluster one PodGroup. It replaces VolcanoQueue: KubeRay runs one batch
	// scheduler per install.
	KAIQueue string
}

// volcanoQueueLabel is the label KubeRay's Volcano integration reads off a RayService (and
// propagates to the RayCluster it creates) to pick which Queue its auto-created PodGroup
// gang-schedules against.
const volcanoQueueLabel = "volcano.sh/queue-name"

// Autoscales reports whether pool's Ray cluster runs Ray's autoscaler, which adds and removes
// worker pods, in its head pod.
func Autoscales(pool *platformv1beta1.ModelPool) bool {
	return ptr.Deref(pool.Spec.ScaleToZero, true) // nil means true
}

// BuildRayService renders a RayService (ray.io/v1) for pool, as a minimal unstructured
// object — only the fields this adapter manages (see the package doc's SSA-discipline
// note). modelSource is the resolved ModelArtifact URI to serve; loraPrefix is the shared
// adapter-registry S3 prefix (empty when pool has no adapters).
func BuildRayService(
	pool *platformv1beta1.ModelPool, modelSource, loraPrefix string, opts Options,
) (*unstructured.Unstructured, error) {
	autoscaling := serveconfig.AutoscalingConfig{
		MinReplicas:           pool.Spec.Autoscaling.MinReplicas,
		MaxReplicas:           pool.Spec.Autoscaling.MaxReplicas,
		TargetOngoingRequests: pool.Spec.Autoscaling.TargetQueueDepth,
	}
	var maxAdapters int32
	if loraPrefix != "" {
		maxAdapters = int32(len(pool.Spec.Adapters))
	}
	serveConfigV2, err := serveconfig.Render(
		pool.Spec.BaseModel, modelSource, autoscaling, pool.Spec.Quantization, loraPrefix, maxAdapters)
	if err != nil {
		return nil, fmt.Errorf("rendering serveConfigV2: %w", err)
	}

	// Ray Serve LLM reads an s3:// model_source (and the LoRA registry) with boto3, so the
	// pods carry the store's endpoint and credentials whenever either points there.
	var loraEnv []any
	if loraPrefix != "" || strings.HasPrefix(modelSource, "s3://") {
		loraEnv = s3Env(opts.ModelStoreEndpoint, opts.ModelStoreRegion)
	}

	head, worker := headGroupSpec(pool, opts.Image, loraEnv), workerGroupSpec(pool, opts.Image, loraEnv)
	if opts.KAIQueue != "" {
		// On the pods too: KubeRay copies a RayService's labels to a Ray cluster only when it makes
		// one, and makes one only when the cluster spec changes. In the pod templates, a new queue (or
		// a move to KAI) changes the spec, so KubeRay rolls a cluster that schedules in it.
		for _, g := range []map[string]any{head, worker} {
			_ = unstructured.SetNestedField(g, opts.KAIQueue, "template", "metadata", "labels", kai.QueueLabel)
		}
	}
	spec := map[string]any{
		"serveConfigV2": serveConfigV2,
		"rayClusterConfig": map[string]any{
			"rayVersion":              opts.RayVersion,
			"enableInTreeAutoscaling": Autoscales(pool),
			"headGroupSpec":           head,
			"workerGroupSpecs":        []any{worker},
		},
	}

	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(RayServiceGVK)
	u.SetName(pool.Name)
	u.SetNamespace(pool.Namespace)
	switch {
	case opts.KAIQueue != "":
		u.SetLabels(map[string]string{kai.QueueLabel: opts.KAIQueue})
	case opts.VolcanoQueue != "":
		u.SetLabels(map[string]string{volcanoQueueLabel: opts.VolcanoQueue})
	}
	if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
		return nil, fmt.Errorf("building RayService spec: %w", err)
	}
	return u, nil
}

// headGroupSpec is fixed shape, not derived from ModelPoolSpec: the head pod never
// scales and carries no model-serving traffic itself (Ray Serve's proxy runs there, but
// the LLM deployment replicas — governed by autoscaling — run on workers). Sized as a
// small, constant floor cost.
func headGroupSpec(pool *platformv1beta1.ModelPool, image string, loraEnv []any) map[string]any {
	headResources := map[string]any{"cpu": headCPU, "memory": headMemory}
	container := map[string]any{
		"name":      headContainerName,
		"image":     image,
		"resources": map[string]any{"requests": headResources, "limits": headResources},
	}
	if len(loraEnv) > 0 {
		container["env"] = loraEnv
	}
	return map[string]any{
		"rayStartParams": map[string]any{"dashboard-host": "0.0.0.0"},
		"template": map[string]any{
			// The pool label the router's egress policy and the pool's NetworkPolicy select.
			"metadata": map[string]any{"labels": map[string]any{platformv1beta1.LabelModelPool: pool.Name}},
			"spec": map[string]any{
				"containers": []any{container},
			},
		},
	}
}

// s3Env carries the credentials and endpoint Ray Serve LLM's loaders need to resolve an
// s3:// model source or LoRA registry against the platform's object store — nothing reads
// AWS_* by default inside the ray-llm image otherwise. With no endpoint (AWS S3 itself) only
// the credentials and region are set. Standard boto3 env vars, set
// on both head and worker: the initial serve-application build (head) and the per-replica
// load (worker) can each resolve these paths depending on Ray Serve LLM's internals. The
// credentials Secret is the store's, mirrored into the pool's namespace by the ModelPool
// reconciler (pkg/backends/modelsync.CredentialsSecretName).
//
// GOTCHA (unverified as of this writing — flagged for live confirmation, not assumed):
// MinIO requires path-style bucket addressing (no wildcard-DNS virtual-hosted-style
// support for a raw in-cluster endpoint); boto3 doesn't expose an env var for this the
// way it does AWS_ENDPOINT_URL, only a programmatic Config(s3={"addressing_style":
// "path"}). Recent botocore versions auto-detect path-style for a non-AWS endpoint_url,
// but this hasn't been confirmed against the specific botocore/s3fs/pyarrow version
// bundled in the ray-llm image — if adapter resolution fails with a virtual-hosted-style
// DNS error, that's the next thing to fix (likely a mounted ~/.aws/config, not an env var).
func s3Env(endpoint, region string) []any {
	secretRef := func(key string) map[string]any {
		return map[string]any{
			"secretKeyRef": map[string]any{"name": modelsync.CredentialsSecretName, "key": key},
		}
	}
	if region == "" {
		region = "us-east-1"
	}
	env := []any{
		map[string]any{"name": "AWS_ACCESS_KEY_ID", "valueFrom": secretRef(modelsync.CredentialsUserKey)},
		map[string]any{"name": "AWS_SECRET_ACCESS_KEY", "valueFrom": secretRef(modelsync.CredentialsPassword)},
	}
	if endpoint != "" {
		env = append(env,
			map[string]any{"name": "AWS_ENDPOINT_URL", "value": endpoint},
			map[string]any{"name": "AWS_ENDPOINT_URL_S3", "value": endpoint})
	}
	// boto3 1.36+ sends a checksum trailer by default, which S3-compatible stores such as GCS
	// reject (SignatureDoesNotMatch, found against GCS 2026-10-23): checksum only where an
	// operation requires it.
	return append(env,
		map[string]any{"name": "AWS_DEFAULT_REGION", "value": region},
		map[string]any{"name": "AWS_EC2_METADATA_DISABLED", "value": "true"},
		map[string]any{"name": "AWS_REQUEST_CHECKSUM_CALCULATION", "value": "when_required"},
		map[string]any{"name": "AWS_RESPONSE_CHECKSUM_VALIDATION", "value": "when_required"})
}

// workerGroupSpec carries the LLM deployment's actual replicas and, when the pool
// requests one, its accelerator profile. replicas starts at minReplicas — KubeRay only
// reads this field at RayCluster creation (see the package doc's GOTCHA); the live
// replica count afterward is Ray Serve's own autoscaler acting through
// enableInTreeAutoscaling, not this operator rewriting the field. With that autoscaler the group's
// own floor is therefore 0 and Serve's min_replicas holds the pool's: a floor copied from the pool
// stayed on the running cluster after the pool was allowed to scale to zero, and kept its GPU worker
// (seen live 2026-12-22).
func workerGroupSpec(pool *platformv1beta1.ModelPool, image string, loraEnv []any) map[string]any {
	resources := map[string]any{"cpu": workerCPU, "memory": workerMemory}
	if hw := pool.Spec.Hardware; hw != nil && hw.Accelerator != "" && hw.Accelerator != "none" {
		count := hw.Count
		if count == 0 {
			count = 1
		}
		resources[gpuResourceName] = fmt.Sprintf("%d", count)
	}

	container := map[string]any{
		"name":      workerContainerName,
		"image":     image,
		"resources": map[string]any{"requests": resources, "limits": resources},
	}
	if len(loraEnv) > 0 {
		container["env"] = loraEnv
	}

	podSpec := map[string]any{"containers": []any{container}}
	if hw := pool.Spec.Hardware; hardware.Accelerated(hw) {
		// The same GPU-node toleration, model affinity and MPS IPC the Standalone engines get.
		scheduling := &corev1.PodSpec{}
		hardware.Apply(scheduling, &corev1.Container{}, hw)
		extra, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(scheduling)
		for _, k := range []string{"tolerations", "affinity", "hostIPC"} {
			if v, ok := extra[k]; ok {
				podSpec[k] = v
			}
		}
	}

	floor := int64(pool.Spec.Autoscaling.MinReplicas)
	if Autoscales(pool) {
		floor = 0
	}
	return map[string]any{
		"groupName": workerGroupName,
		// unstructured.SetNestedMap panics on int32 ("cannot deep copy int32" — verified
		// live; it only accepts int64 among integer kinds), so ModelPoolAutoscaling's
		// int32 fields must be widened explicitly rather than passed through as-is.
		"replicas":       int64(pool.Spec.Autoscaling.MinReplicas),
		"minReplicas":    floor,
		"maxReplicas":    int64(pool.Spec.Autoscaling.MaxReplicas),
		"rayStartParams": map[string]any{},
		"template": map[string]any{
			// The pool label the router's egress policy and the pool's NetworkPolicy select.
			"metadata": map[string]any{"labels": map[string]any{platformv1beta1.LabelModelPool: pool.Name}},
			"spec":     podSpec,
		},
	}
}
