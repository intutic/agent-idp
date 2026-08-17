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

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/pkg/ray/serveconfig"
)

// gpuResourceName is the standard NVIDIA device-plugin resource key GPU requests/limits
// are expressed under — the one accelerator mapping this adapter can make without a
// cloud- or node-pool-specific nodeSelector/toleration, which belongs in prod Helm values
// (M11), not here. Real GPU scheduling is asserted end-to-end in M12.
const gpuResourceName = "nvidia.com/gpu"

// headContainerName/workerContainerName name the one container each pod template carries.
const (
	headContainerName   = "ray-head"
	workerContainerName = "ray-worker"
	workerGroupName     = "worker"
)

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
}

// BuildRayService renders a RayService (ray.io/v1) for pool, as a minimal unstructured
// object — only the fields this adapter manages (see the package doc's SSA-discipline
// note). modelSource is the resolved ModelArtifact URI to serve; loraPrefix is the shared
// adapter-registry S3 prefix (empty when pool has no adapters).
func BuildRayService(
	pool *platformv1alpha1.ModelPool, modelSource, loraPrefix string, opts Options,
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

	spec := map[string]any{
		"serveConfigV2": serveConfigV2,
		"rayClusterConfig": map[string]any{
			"rayVersion":              opts.RayVersion,
			"enableInTreeAutoscaling": pool.Spec.ScaleToZero,
			"headGroupSpec":           headGroupSpec(opts.Image),
			"workerGroupSpecs":        []any{workerGroupSpec(pool, opts.Image)},
		},
	}

	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(RayServiceGVK)
	u.SetName(pool.Name)
	u.SetNamespace(pool.Namespace)
	if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
		return nil, fmt.Errorf("building RayService spec: %w", err)
	}
	return u, nil
}

// headGroupSpec is fixed shape, not derived from ModelPoolSpec: the head pod never
// scales and carries no model-serving traffic itself (Ray Serve's proxy runs there, but
// the LLM deployment replicas — governed by autoscaling — run on workers). Sized as a
// small, constant floor cost.
func headGroupSpec(image string) map[string]any {
	headResources := map[string]any{"cpu": headCPU, "memory": headMemory}
	return map[string]any{
		"rayStartParams": map[string]any{"dashboard-host": "0.0.0.0"},
		"template": map[string]any{
			"spec": map[string]any{
				"containers": []any{
					map[string]any{
						"name":      headContainerName,
						"image":     image,
						"resources": map[string]any{"requests": headResources, "limits": headResources},
					},
				},
			},
		},
	}
}

// workerGroupSpec carries the LLM deployment's actual replicas and, when the pool
// requests one, its accelerator profile. replicas starts at minReplicas — KubeRay only
// reads this field at RayCluster creation (see the package doc's GOTCHA); the live
// replica count afterward is Ray Serve's own autoscaler acting through
// enableInTreeAutoscaling, not this operator rewriting the field.
func workerGroupSpec(pool *platformv1alpha1.ModelPool, image string) map[string]any {
	resources := map[string]any{"cpu": workerCPU, "memory": workerMemory}
	if hw := pool.Spec.Hardware; hw != nil && hw.Accelerator != "" && hw.Accelerator != "none" {
		count := hw.Count
		if count == 0 {
			count = 1
		}
		resources[gpuResourceName] = fmt.Sprintf("%d", count)
	}

	return map[string]any{
		"groupName": workerGroupName,
		// unstructured.SetNestedMap panics on int32 ("cannot deep copy int32" — verified
		// live; it only accepts int64 among integer kinds), so ModelPoolAutoscaling's
		// int32 fields must be widened explicitly rather than passed through as-is.
		"replicas":       int64(pool.Spec.Autoscaling.MinReplicas),
		"minReplicas":    int64(pool.Spec.Autoscaling.MinReplicas),
		"maxReplicas":    int64(pool.Spec.Autoscaling.MaxReplicas),
		"rayStartParams": map[string]any{},
		"template": map[string]any{
			"spec": map[string]any{
				"containers": []any{
					map[string]any{
						"name":      workerContainerName,
						"image":     image,
						"resources": map[string]any{"requests": resources, "limits": resources},
					},
				},
			},
		},
	}
}
