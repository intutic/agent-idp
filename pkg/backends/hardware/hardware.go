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
	"fmt"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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

// Node labels that say which GPU a node has and how it shares it: GKE's, and those NVIDIA's GPU
// Feature Discovery (the GPU Operator) sets.
const (
	gkeAcceleratorLabel = "cloud.google.com/gke-accelerator"
	gkeSharingLabel     = "cloud.google.com/gke-gpu-sharing-strategy"
	gkePartitionLabel   = "cloud.google.com/gke-gpu-partition-size"
	gfdProductLabel     = "nvidia.com/gpu.product"
	gfdSharingLabel     = "nvidia.com/gpu.sharing-strategy"
	gfdMIGStrategyLabel = "nvidia.com/mig.strategy"
)

// gpuModel is how each accelerator value is named on nodes: GKE's accelerator label values,
// GPU Feature Discovery's product label values, and the product name a DRA driver publishes.
type gpuModel struct {
	gke, gfd, dra []string
}

var gpuModels = map[string]gpuModel{
	"gpu-l4": {gke: []string{"nvidia-l4"}, gfd: []string{"NVIDIA-L4"}, dra: []string{"NVIDIA L4"}},
	"gpu-a100": {gke: []string{"nvidia-tesla-a100", "nvidia-a100-80gb"},
		gfd: []string{"NVIDIA-A100-SXM4-40GB", "NVIDIA-A100-SXM4-80GB", "NVIDIA-A100-PCIE-40GB", "NVIDIA-A100-80GB-PCIe"},
		dra: []string{"NVIDIA A100-SXM4-40GB", "NVIDIA A100-SXM4-80GB", "NVIDIA A100-PCIE-40GB", "NVIDIA A100 80GB PCIe"}},
	"gpu-h100": {gke: []string{"nvidia-h100-80gb", "nvidia-h100-mega-80gb"},
		gfd: []string{"NVIDIA-H100-80GB-HBM3", "NVIDIA-H100-PCIe", "NVIDIA-H100-NVL"},
		dra: []string{"NVIDIA H100 80GB HBM3", "NVIDIA H100 PCIe", "NVIDIA H100 NVL"}},
	"gpu-b200": {gke: []string{"nvidia-b200"}, gfd: []string{"NVIDIA-B200"}, dra: []string{"NVIDIA B200"}},
}

// sharing is how a fractional value shows on nodes: GKE's sharing strategy and GPU Feature
// Discovery's ("" for MIG, which both mark differently).
var sharing = map[string]struct{ gke, gfd string }{
	"timeslice": {gke: "time-sharing", gfd: "time-slicing"},
	"mps":       {gke: "mps", gfd: "mps"},
}

// Class is the platform's name for a GPU called product by a node's label or by the DRA driver, and
// product itself when the platform has no name for it.
func Class(product string) string {
	for class, m := range gpuModels {
		if slices.Contains(m.gke, product) || slices.Contains(m.gfd, product) || slices.Contains(m.dra, product) {
			return class
		}
	}
	return product
}

// OfNode is the class of the GPUs on a node with these labels, and how the node shares them:
// timeslice, mps, mig or none.
func OfNode(labels map[string]string) (class, sharedBy string) {
	product, partition := labels[gkeAcceleratorLabel], labels[gkePartitionLabel] != ""
	if product == "" {
		product = labels[gfdProductLabel]
	}
	// GPU Feature Discovery adds how a GPU is shared to its product.
	model, _, slice := strings.Cut(strings.TrimSuffix(product, "-SHARED"), "-MIG-")
	switch class = Class(model); {
	case product == "":
		class = string(GPUResourceName)
	case class == model:
		class = product
	}
	if partition || slice {
		return class, "mig"
	}
	for name, by := range sharing {
		if labels[gkeSharingLabel] == by.gke || labels[gfdSharingLabel] == by.gfd {
			return class, name
		}
	}
	return class, "none"
}

// fractional answers h's GPU-sharing strategy, "" when it asks for whole GPUs.
func fractional(h *platformv1beta1.HardwareSpec) string {
	if h.Fractional == "none" || h.Fractional == FractionalKAI {
		return "" // a KAI share sits on a whole, unshared GPU: KAI does the sharing, not the node
	}
	return h.Fractional
}

// FractionalKAI is hardware.fractional for KAI Scheduler's GPU sharing: the pod requests no
// nvidia.com/gpu and carries KAI's gpu-fraction annotation; KAI reserves the GPU and places
// several such pods on it.
const FractionalKAI = "kai"

// KAIShare reports whether h asks for a KAI GPU share.
func KAIShare(h *platformv1beta1.HardwareSpec) bool {
	return Accelerated(h) && h.Fractional == FractionalKAI && h.GPUFraction != ""
}

// MemoryShare is the share of one GPU's memory an engine on h must keep to, as "0.5", or "" when
// it may size itself to what it sees: a KAI share whose memory KAI does not cap, or a time-sliced
// or MPS GPU given a gpuFraction (nothing caps a pod's memory on either).
func MemoryShare(h *platformv1beta1.HardwareSpec, kaiMemoryIsolated bool) string {
	if !Accelerated(h) || h.GPUFraction == "" {
		return ""
	}
	switch h.Fractional {
	case FractionalKAI:
		if !kaiMemoryIsolated {
			return h.GPUFraction
		}
	case "timeslice", "mps":
		return h.GPUFraction
	}
	return ""
}

// PodAnnotations are the pod annotations h needs: KAI's gpu-fraction for a KAI share, else none.
func PodAnnotations(h *platformv1beta1.HardwareSpec) map[string]string {
	if !KAIShare(h) {
		return nil
	}
	return map[string]string{"gpu-fraction": h.GPUFraction}
}

// Apply adds the GPU request/limit to container, and to podSpec the GPU-node toleration and a
// node affinity for the GPU model and sharing h asks for; a no-op when h is not accelerated, so
// callers can always call it.
func Apply(podSpec *corev1.PodSpec, container *corev1.Container, h *platformv1beta1.HardwareSpec) {
	if !Accelerated(h) {
		return
	}
	// A KAI share requests no device: KAI refuses a pod that also asks for a whole GPU.
	if !KAIShare(h) {
		qty := *resource.NewQuantity(count(h), resource.DecimalSI)
		if container.Resources.Limits == nil {
			container.Resources.Limits = corev1.ResourceList{}
		}
		if container.Resources.Requests == nil {
			container.Resources.Requests = corev1.ResourceList{}
		}
		container.Resources.Limits[GPUResourceName] = qty
		container.Resources.Requests[GPUResourceName] = qty
	}
	podSpec.Tolerations = append(podSpec.Tolerations, corev1.Toleration{
		Key: gpuTaintKey, Operator: corev1.TolerationOpEqual, Value: gpuTaintValue, Effect: corev1.TaintEffectNoSchedule,
	})
	if terms := NodeTerms(h); len(terms) > 0 {
		if podSpec.Affinity == nil {
			podSpec.Affinity = &corev1.Affinity{}
		}
		if podSpec.Affinity.NodeAffinity == nil {
			podSpec.Affinity.NodeAffinity = &corev1.NodeAffinity{}
		}
		podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = &corev1.NodeSelector{NodeSelectorTerms: terms}
	}
	if fractional(h) == "mps" {
		podSpec.HostIPC = true // an MPS client reaches the node's MPS control daemon over IPC
	}
}

// NodeTerms are the node selector terms (any one matches) for the GPU model and sharing h asks
// for: one for GKE's labels and one for GPU Feature Discovery's. Nil when h names a model this
// package does not know and no sharing, so any GPU node serves.
func NodeTerms(h *platformv1beta1.HardwareSpec) []corev1.NodeSelectorTerm {
	in := func(key string, values ...string) corev1.NodeSelectorRequirement {
		return corev1.NodeSelectorRequirement{Key: key, Operator: corev1.NodeSelectorOpIn, Values: values}
	}
	model, known := gpuModels[h.Accelerator]
	var gke, gfd []corev1.NodeSelectorRequirement
	if known {
		gke = append(gke, in(gkeAcceleratorLabel, model.gke...))
	}
	switch f := fractional(h); f {
	case "":
		if known {
			gfd = append(gfd, in(gfdProductLabel, model.gfd...))
		}
	case "mig":
		// GPU Feature Discovery names a MIG slice's product "<model>-MIG-<profile>", which a node
		// selector cannot match by prefix: on its nodes a mig workload takes any MIG slice.
		gke = append(gke, corev1.NodeSelectorRequirement{Key: gkePartitionLabel, Operator: corev1.NodeSelectorOpExists})
		gfd = append(gfd, in(gfdMIGStrategyLabel, "single"))
	default:
		gke = append(gke, in(gkeSharingLabel, sharing[f].gke))
		if known {
			shared := make([]string, 0, 2*len(model.gfd))
			for _, p := range model.gfd { // a shared GPU's product carries -SHARED unless renamed
				shared = append(shared, p, p+"-SHARED")
			}
			gfd = append(gfd, in(gfdProductLabel, shared...))
		}
		gfd = append(gfd, in(gfdSharingLabel, sharing[f].gfd))
	}
	var terms []corev1.NodeSelectorTerm
	for _, t := range [][]corev1.NodeSelectorRequirement{gke, gfd} {
		if len(t) > 0 {
			terms = append(terms, corev1.NodeSelectorTerm{MatchExpressions: t})
		}
	}
	return terms
}

// DRA allocation: a GPU as a ResourceClaim of NVIDIA's DRA driver instead of the device plugin's
// nvidia.com/gpu count.
const (
	// AllocationDRA is the operator's GPU_ALLOCATION value that turns DRA allocation on.
	AllocationDRA = "dra"
	// DRADeviceClass is the DeviceClass NVIDIA's DRA driver installs for whole GPUs.
	DRADeviceClass = "gpu.nvidia.com"
	// claimName is the pod's name for its GPU claim.
	claimName = "gpu"
)

// ClaimTemplate is the ResourceClaimTemplate for h's GPUs: count of DRADeviceClass, of the model
// h names (by the driver's productName attribute) when this package knows it.
func ClaimTemplate(name, namespace string, h *platformv1beta1.HardwareSpec) *resourcev1.ResourceClaimTemplate {
	req := &resourcev1.ExactDeviceRequest{DeviceClassName: DRADeviceClass,
		AllocationMode: resourcev1.DeviceAllocationModeExactCount, Count: count(h)}
	if model, ok := gpuModels[h.Accelerator]; ok {
		quoted := make([]string, len(model.dra))
		for i, p := range model.dra {
			quoted[i] = strconv.Quote(p)
		}
		req.Selectors = []resourcev1.DeviceSelector{{CEL: &resourcev1.CELDeviceSelector{
			Expression: fmt.Sprintf("device.attributes['%s'].productName in [%s]", DRADeviceClass, strings.Join(quoted, ", "))}}}
	}
	return &resourcev1.ResourceClaimTemplate{
		TypeMeta:   metav1.TypeMeta{APIVersion: resourcev1.SchemeGroupVersion.String(), Kind: "ResourceClaimTemplate"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: resourcev1.ResourceClaimTemplateSpec{Spec: resourcev1.ResourceClaimSpec{Devices: resourcev1.DeviceClaim{
			Requests: []resourcev1.DeviceRequest{{Name: claimName, Exactly: req}}}}},
	}
}

// UseClaim moves a pod Apply set up for the device plugin onto the ResourceClaimTemplate
// template: each container's nvidia.com/gpu count becomes the pod's GPU claim, and the node
// affinity goes, since the claim's selector picks the GPU model. The GPU-node toleration stays.
func UseClaim(podSpec *corev1.PodSpec, template string) {
	claimed := false
	for _, list := range [][]corev1.Container{podSpec.InitContainers, podSpec.Containers} {
		for i := range list {
			c := &list[i]
			if _, ok := c.Resources.Limits[GPUResourceName]; !ok {
				continue
			}
			delete(c.Resources.Limits, GPUResourceName)
			delete(c.Resources.Requests, GPUResourceName)
			c.Resources.Claims = append(c.Resources.Claims, corev1.ResourceClaim{Name: claimName})
			claimed = true
		}
	}
	if !claimed {
		return
	}
	podSpec.ResourceClaims = append(podSpec.ResourceClaims, corev1.PodResourceClaim{Name: claimName, ResourceClaimTemplateName: &template})
	if a := podSpec.Affinity; a != nil && a.NodeAffinity != nil {
		a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = nil
	}
}
