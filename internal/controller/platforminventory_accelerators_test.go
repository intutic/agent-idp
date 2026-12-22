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
	"fmt"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/backends/hardware"
)

// gpuList is a resource list of n GPUs.
func gpuList(n int64) corev1.ResourceList {
	return corev1.ResourceList{hardware.GPUResourceName: *resource.NewQuantity(n, resource.DecimalSI)}
}

func gpuNode(name string, gpus int64, labels map[string]string) corev1.Node {
	return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}, Status: corev1.NodeStatus{Allocatable: gpuList(gpus)}}
}

// gpuPod is a running pod on node whose containers request gpus each.
func gpuPod(namespace, name, node string, gpus ...int64) corev1.Pod {
	p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Spec: corev1.PodSpec{NodeName: node}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	for i, n := range gpus {
		p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: fmt.Sprintf("c%d", i), Image: "i",
			Resources: corev1.ResourceRequirements{Limits: gpuList(n), Requests: gpuList(n)}})
	}
	return p
}

// draSlice offers GPUs of a product on node, as NVIDIA's DRA driver does.
func draSlice(name, node string, generation int64, product string, devices ...string) resourcev1.ResourceSlice {
	s := resourcev1.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: resourcev1.ResourceSliceSpec{Driver: "gpu.nvidia.com", NodeName: &node,
		Pool: resourcev1.ResourcePool{Name: node, Generation: generation, ResourceSliceCount: 1}}}
	for _, d := range devices {
		s.Spec.Devices = append(s.Spec.Devices, resourcev1.Device{Name: d, Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
			"type": {StringValue: ptr.To("gpu")}, "productName": {StringValue: &product}}})
	}
	return s
}

// draClaim holds devices of node's pool.
func draClaim(name, node string, devices ...string) resourcev1.ResourceClaim {
	c := resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name}, Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{}}}
	for _, d := range devices {
		c.Status.Allocation.Devices.Results = append(c.Status.Allocation.Devices.Results,
			resourcev1.DeviceRequestAllocationResult{Request: "gpu", Driver: "gpu.nvidia.com", Pool: node, Device: d})
	}
	return c
}

func TestInventoryAccelerators(t *testing.T) {
	const devicePlugin, dra, kai = platformv1beta1.AcceleratorDevicePlugin, platformv1beta1.AcceleratorDRA, platformv1beta1.AcceleratorKAI
	l4 := map[string]string{"cloud.google.com/gke-accelerator": "nvidia-l4"}
	changed := func(p corev1.Pod, change func(*corev1.Pod)) corev1.Pod {
		change(&p)
		return p
	}
	for name, tc := range map[string]struct {
		nodes  []corev1.Node
		pods   []corev1.Pod
		slices []resourcev1.ResourceSlice
		claims []resourcev1.ResourceClaim
		want   []platformv1beta1.InventoryAccelerator
	}{
		"no GPUs": {},
		"two nodes of one class and one of another": {
			nodes: []corev1.Node{gpuNode("a", 2, l4), gpuNode("b", 1, l4), gpuNode("c", 8, map[string]string{"nvidia.com/gpu.product": "NVIDIA-H100-PCIe"})},
			pods:  []corev1.Pod{gpuPod("ns", "one", "a", 1), gpuPod("ns", "none", "a", 0), gpuPod("ns", "four", "c", 3, 1)},
			want:  []platformv1beta1.InventoryAccelerator{{Class: "gpu-h100", Mechanism: devicePlugin, Sharing: "none", Nodes: 1, Allocatable: 8, Requested: 4}, {Class: "gpu-l4", Mechanism: devicePlugin, Sharing: "none", Nodes: 2, Allocatable: 3, Requested: 1}}},
		"finished pods hold nothing": {nodes: []corev1.Node{gpuNode("a", 4, l4)},
			pods: []corev1.Pod{changed(gpuPod("ns", "done", "a", 1), func(p *corev1.Pod) { p.Status.Phase = corev1.PodSucceeded }),
				changed(gpuPod("ns", "failed", "a", 1), func(p *corev1.Pod) { p.Status.Phase = corev1.PodFailed }),
				changed(gpuPod("ns", "starting", "a", 1), func(p *corev1.Pod) { p.Status.Phase = corev1.PodPending })},
			want: []platformv1beta1.InventoryAccelerator{{Class: "gpu-l4", Mechanism: devicePlugin, Sharing: "none", Nodes: 1, Allocatable: 4, Requested: 1}}},
		"init containers share the pod's GPUs, sidecars do not": {nodes: []corev1.Node{gpuNode("a", 8, l4)},
			pods: []corev1.Pod{changed(gpuPod("ns", "p", "a", 1), func(p *corev1.Pod) {
				p.Spec.InitContainers = gpuPod("", "", "", 1, 1).Spec.Containers
				p.Spec.InitContainers[1].RestartPolicy = ptr.To(corev1.ContainerRestartPolicyAlways)
			}), changed(gpuPod("ns", "q", "a", 1), func(p *corev1.Pod) { p.Spec.InitContainers = gpuPod("", "", "", 3).Spec.Containers })},
			want: []platformv1beta1.InventoryAccelerator{{Class: "gpu-l4", Mechanism: devicePlugin, Sharing: "none", Nodes: 1, Allocatable: 8, Requested: 5}}},
		"a time-sliced node beside a whole one": {
			nodes: []corev1.Node{gpuNode("a", 1, l4), gpuNode("b", 10, map[string]string{"cloud.google.com/gke-accelerator": "nvidia-l4", "cloud.google.com/gke-gpu-sharing-strategy": "time-sharing"})},
			pods:  []corev1.Pod{gpuPod("ns", "p", "b", 1)},
			want:  []platformv1beta1.InventoryAccelerator{{Class: "gpu-l4", Mechanism: devicePlugin, Sharing: "none", Nodes: 1, Allocatable: 1}, {Class: "gpu-l4", Mechanism: devicePlugin, Sharing: "timeslice", Nodes: 1, Allocatable: 10, Requested: 1}}},
		"one of two GPUs shared by KAI": {nodes: []corev1.Node{gpuNode("a", 2, l4)},
			pods: []corev1.Pod{gpuPod("kai-resource-reservation", "gpu-reservation-a", "a", 1), gpuPod("ns", "half", "a", 0)},
			want: []platformv1beta1.InventoryAccelerator{{Class: "gpu-l4", Mechanism: devicePlugin, Sharing: "none", Nodes: 1, Allocatable: 1}, {Class: "gpu-l4", Mechanism: kai, Sharing: "kai", Nodes: 1, Allocatable: 1, Requested: 1}}},
		"a node with no label": {nodes: []corev1.Node{gpuNode("a", 1, nil)},
			want: []platformv1beta1.InventoryAccelerator{{Class: "nvidia.com/gpu", Mechanism: devicePlugin, Sharing: "none", Nodes: 1, Allocatable: 1}}},
		"DRA": {
			slices: []resourcev1.ResourceSlice{draSlice("a-1", "a", 2, "NVIDIA L4", "gpu-0", "gpu-1"), draSlice("a-0", "a", 1, "NVIDIA L4", "gpu-0", "gpu-9"), draSlice("b-1", "b", 1, "NVIDIA L4", "gpu-0"),
				draSlice("c-1", "c", 1, "NVIDIA H200", "gpu-0"),
				func() resourcev1.ResourceSlice {
					s := draSlice("d-1", "d", 1, "NVIDIA L4", "nic-0")
					s.Spec.Driver = "nic.example.com"
					return s
				}(),
				func() resourcev1.ResourceSlice {
					s := draSlice("e-1", "e", 1, "NVIDIA A100-SXM4-40GB", "gpu-0-mig-1")
					s.Spec.Devices[0].Attributes["type"] = resourcev1.DeviceAttribute{StringValue: ptr.To("mig")}
					return s
				}()},
			claims: []resourcev1.ResourceClaim{draClaim("one", "a", "gpu-0"), draClaim("shares-it", "a", "gpu-0"), draClaim("gone", "a", "gpu-9"),
				{ObjectMeta: metav1.ObjectMeta{Name: "waiting"}},
				func() resourcev1.ResourceClaim {
					c := draClaim("monitor", "b", "gpu-0")
					c.Status.Allocation.Devices.Results[0].AdminAccess = ptr.To(true)
					return c
				}(),
				func() resourcev1.ResourceClaim {
					c := draClaim("other-driver", "c", "gpu-0")
					c.Status.Allocation.Devices.Results[0].Driver = "nic.example.com"
					return c
				}()},
			want: []platformv1beta1.InventoryAccelerator{{Class: "NVIDIA H200", Mechanism: dra, Sharing: "none", Nodes: 1, Allocatable: 1}, {Class: "gpu-l4", Mechanism: dra, Sharing: "none", Nodes: 2, Allocatable: 3, Requested: 1}}},
	} {
		if got := inventoryAccelerators(tc.nodes, tc.pods, tc.slices, tc.claims); !slices.Equal(got, tc.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, tc.want)
		}
	}

	many := make([]corev1.Node, 40)
	for i := range many {
		many[i] = gpuNode(fmt.Sprintf("n%d", i), 1, map[string]string{"nvidia.com/gpu.product": fmt.Sprintf("GPU-%d", i)})
	}
	if got := inventoryAccelerators(many, nil, nil, nil); len(got) != 32 {
		t.Errorf("%d entries, want the 32 the schema admits", len(got))
	}
}
