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

// Package hardware translates ModelPool.spec.hardware into the pod-level facts the
// Standalone serving builders (pkg/backends/vllmstandalone, pkg/backends/sglangstandalone)
// share: whether the pool asked for an accelerator at all, and the GPU resource request plus
// the scheduling toleration that lands the pod on a GPU node. It exists so the two engines
// cannot drift in how they read the same field — before it, the Standalone path ignored
// spec.hardware entirely and only pkg/ray honoured it.
package hardware

import (
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// GPUResourceName is the extended resource NVIDIA's device plugin advertises.
const GPUResourceName corev1.ResourceName = "nvidia.com/gpu"

// gpuTaintKey/gpuTaintValue is the taint GKE (and the NVIDIA operator's default) puts on GPU
// nodes so that only pods that ask for a GPU land there.
const (
	gpuTaintKey   = "nvidia.com/gpu"
	gpuTaintValue = "present"
)

// Accelerated reports whether h asks for a GPU: an accelerator of the gpu-* family with a
// positive count. TPUs are declared in the enum but no Standalone engine here serves on them,
// so they are deliberately not "accelerated" for this package's purposes.
func Accelerated(h *platformv1beta1.HardwareSpec) bool {
	return h != nil && strings.HasPrefix(h.Accelerator, "gpu-") && count(h) > 0
}

func count(h *platformv1beta1.HardwareSpec) int64 {
	if h == nil {
		return 0
	}
	if h.Count == 0 {
		return 1 // the CRD default; a typed zero means "unset" here
	}
	return int64(h.Count)
}

// Apply adds the GPU request/limit to container and the GPU-node toleration to podSpec when h
// is accelerated; a no-op otherwise, so callers can always call it.
func Apply(podSpec *corev1.PodSpec, container *corev1.Container, h *platformv1beta1.HardwareSpec) {
	if !Accelerated(h) {
		return
	}
	qty := *resource.NewQuantity(count(h), resource.DecimalSI)
	if container.Resources.Limits == nil {
		container.Resources.Limits = corev1.ResourceList{}
	}
	if container.Resources.Requests == nil {
		container.Resources.Requests = corev1.ResourceList{}
	}
	container.Resources.Limits[GPUResourceName] = qty
	container.Resources.Requests[GPUResourceName] = qty
	podSpec.Tolerations = append(podSpec.Tolerations, corev1.Toleration{
		Key: gpuTaintKey, Operator: corev1.TolerationOpEqual, Value: gpuTaintValue, Effect: corev1.TaintEffectNoSchedule,
	})
}
