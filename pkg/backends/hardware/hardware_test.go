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

package hardware

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

func TestAccelerated(t *testing.T) {
	cases := []struct {
		name string
		h    *platformv1beta1.HardwareSpec
		want bool
	}{
		{"nil", nil, false},
		{"none", &platformv1beta1.HardwareSpec{Accelerator: "none"}, false},
		{"l4 default count", &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4"}, true},
		{"l4 count 2", &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 2}, true},
		{"tpu", &platformv1beta1.HardwareSpec{Accelerator: "tpu-v5e"}, false},
	}
	for _, c := range cases {
		if got := Accelerated(c.h); got != c.want {
			t.Errorf("%s: Accelerated = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestApply(t *testing.T) {
	pod := &corev1.PodSpec{}
	container := &corev1.Container{}
	Apply(pod, container, nil)
	if len(pod.Tolerations) != 0 || len(container.Resources.Limits) != 0 {
		t.Fatal("Apply must be a no-op without an accelerator")
	}

	Apply(pod, container, &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 2})
	if got := container.Resources.Limits[GPUResourceName]; got.Value() != 2 {
		t.Errorf("gpu limit = %v, want 2", got)
	}
	if got := container.Resources.Requests[GPUResourceName]; got.Value() != 2 {
		t.Errorf("gpu request = %v, want 2", got)
	}
	if len(pod.Tolerations) != 1 || pod.Tolerations[0].Key != "nvidia.com/gpu" || pod.Tolerations[0].Effect != corev1.TaintEffectNoSchedule {
		t.Errorf("tolerations = %+v, want the nvidia.com/gpu=present:NoSchedule toleration", pod.Tolerations)
	}
}

func TestNodeTerms(t *testing.T) {
	term := func(terms []corev1.NodeSelectorTerm, key string) []string {
		for _, tm := range terms {
			for _, r := range tm.MatchExpressions {
				if r.Key == key {
					return append(r.Values, string(r.Operator))
				}
			}
		}
		return nil
	}
	l4 := NodeTerms(&platformv1beta1.HardwareSpec{Accelerator: "gpu-l4"})
	if len(l4) != 2 || !slices.Equal(term(l4, gkeAcceleratorLabel), []string{"nvidia-l4", "In"}) ||
		!slices.Equal(term(l4, gfdProductLabel), []string{"NVIDIA-L4", "In"}) {
		t.Errorf("gpu-l4: %+v, want a GKE term and a GPU Feature Discovery term (either matches)", l4)
	}
	ts := NodeTerms(&platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Fractional: "timeslice"})
	if !slices.Equal(term(ts, gkeSharingLabel), []string{"time-sharing", "In"}) || !slices.Equal(term(ts, gfdSharingLabel), []string{"time-slicing", "In"}) ||
		!slices.Contains(term(ts, gfdProductLabel), "NVIDIA-L4-SHARED") {
		t.Errorf("timeslice: %+v", ts)
	}
	if len(ts[0].MatchExpressions) != 2 {
		t.Errorf("timeslice GKE term %+v: want the model and the sharing strategy together", ts[0])
	}
	mig := NodeTerms(&platformv1beta1.HardwareSpec{Accelerator: "gpu-h100", Fractional: "mig"})
	if !slices.Equal(term(mig, gkePartitionLabel), []string{"Exists"}) || !slices.Equal(term(mig, gfdMIGStrategyLabel), []string{"single", "In"}) ||
		term(mig, gfdProductLabel) != nil {
		t.Errorf("mig: %+v", mig)
	}
}

func TestApplySharing(t *testing.T) {
	pod, c := &corev1.PodSpec{}, &corev1.Container{}
	Apply(pod, c, &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Fractional: "mps", Count: 1})
	if !pod.HostIPC || pod.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		t.Errorf("mps: hostIPC=%v affinity=%+v", pod.HostIPC, pod.Affinity)
	}
	if got := c.Resources.Limits[GPUResourceName]; got.Value() != 1 {
		t.Errorf("a GPU share is requested as one nvidia.com/gpu, got %v", got)
	}
	pod = &corev1.PodSpec{}
	Apply(pod, &corev1.Container{}, &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Fractional: "timeslice"})
	if pod.HostIPC {
		t.Error("only MPS needs the node's IPC namespace")
	}
}

func TestApplyKAIShare(t *testing.T) {
	h := &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Fractional: FractionalKAI, GPUFraction: "0.5"}
	var spec corev1.PodSpec
	var ctr corev1.Container
	Apply(&spec, &ctr, h)
	if _, ok := ctr.Resources.Limits[GPUResourceName]; ok {
		t.Errorf("limits %v: a KAI share requests no whole GPU", ctr.Resources.Limits)
	}
	if len(spec.Tolerations) != 1 || spec.Affinity == nil {
		t.Errorf("tolerations %v, affinity %v: it still runs on the GPU nodes of its model", spec.Tolerations, spec.Affinity)
	}
	// The share sits on a whole GPU: the model's nodes, without a node sharing strategy.
	if terms := NodeTerms(h); !reflect.DeepEqual(terms, NodeTerms(&platformv1beta1.HardwareSpec{Accelerator: "gpu-l4"})) {
		t.Errorf("node terms %v", terms)
	}
	if a := PodAnnotations(h); a["gpu-fraction"] != "0.5" || len(a) != 1 {
		t.Errorf("annotations %v", a)
	}
	if a := PodAnnotations(&platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Fractional: "timeslice"}); a != nil {
		t.Errorf("annotations %v: only a KAI share has one", a)
	}
}

func TestDRA(t *testing.T) {
	h := &platformv1beta1.HardwareSpec{Accelerator: "gpu-h100", Count: 2}
	tmpl := ClaimTemplate("pool-gpu", "ns", h)
	req := tmpl.Spec.Spec.Devices.Requests[0].Exactly
	if req.DeviceClassName != DRADeviceClass || req.Count != 2 || len(req.Selectors) != 1 ||
		!strings.Contains(req.Selectors[0].CEL.Expression, `"NVIDIA H100 80GB HBM3"`) {
		t.Errorf("claim template request %+v", req)
	}
	pod, c := &corev1.PodSpec{}, &corev1.Container{}
	Apply(pod, c, h)
	pod.Containers = []corev1.Container{*c, {Name: "sidecar"}}
	UseClaim(pod, "pool-gpu")
	if _, ok := pod.Containers[0].Resources.Limits[GPUResourceName]; ok {
		t.Error("the nvidia.com/gpu count must go under DRA")
	}
	if len(pod.Containers[0].Resources.Claims) != 1 || len(pod.Containers[1].Resources.Claims) != 0 {
		t.Errorf("claims: GPU container %v, sidecar %v; want only the GPU container to claim", pod.Containers[0].Resources.Claims, pod.Containers[1].Resources.Claims)
	}
	if len(pod.ResourceClaims) != 1 || *pod.ResourceClaims[0].ResourceClaimTemplateName != "pool-gpu" {
		t.Errorf("pod claims %+v", pod.ResourceClaims)
	}
	if pod.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
		t.Error("the claim's selector picks the model; the node affinity must go")
	}
	if len(pod.Tolerations) != 1 {
		t.Error("GPU nodes stay tainted under DRA: keep the toleration")
	}
	cpu := &corev1.PodSpec{Containers: []corev1.Container{{Name: "x"}}}
	UseClaim(cpu, "t")
	if len(cpu.ResourceClaims) != 0 {
		t.Error("a pod without a GPU gets no claim")
	}
}

func TestOfNode(t *testing.T) {
	for name, tc := range map[string]struct {
		labels         map[string]string
		class, sharing string
	}{
		"GKE":                       {map[string]string{gkeAcceleratorLabel: "nvidia-l4"}, "gpu-l4", "none"},
		"GKE, time-shared":          {map[string]string{gkeAcceleratorLabel: "nvidia-l4", gkeSharingLabel: "time-sharing"}, "gpu-l4", "timeslice"},
		"GKE, partitioned":          {map[string]string{gkeAcceleratorLabel: "nvidia-tesla-a100", gkePartitionLabel: "1g.5gb"}, "gpu-a100", "mig"},
		"GPU Feature Discovery":     {map[string]string{gfdProductLabel: "NVIDIA-H100-PCIe", gfdSharingLabel: "none"}, "gpu-h100", "none"},
		"shared under MPS":          {map[string]string{gfdProductLabel: "NVIDIA-L4-SHARED", gfdSharingLabel: "mps"}, "gpu-l4", "mps"},
		"a MIG slice":               {map[string]string{gfdProductLabel: "NVIDIA-A100-SXM4-40GB-MIG-1g.5gb"}, "gpu-a100", "mig"},
		"MIG allowed, but not used": {map[string]string{gfdProductLabel: "NVIDIA-A100-SXM4-40GB", gfdMIGStrategyLabel: "single"}, "gpu-a100", "none"},
		"one without a name":        {map[string]string{gkeAcceleratorLabel: "nvidia-tesla-t4"}, "nvidia-tesla-t4", "none"},
		"its slice without a name":  {map[string]string{gfdProductLabel: "NVIDIA-H200-MIG-1g.18gb"}, "NVIDIA-H200-MIG-1g.18gb", "mig"},
		"its share without a name":  {map[string]string{gfdProductLabel: "Tesla-T4-SHARED", gfdSharingLabel: "time-slicing"}, "Tesla-T4-SHARED", "timeslice"},
		"no label":                  {nil, "nvidia.com/gpu", "none"},
	} {
		if class, sharing := OfNode(tc.labels); class != tc.class || sharing != tc.sharing {
			t.Errorf("%s: got %s, %s; want %s, %s", name, class, sharing, tc.class, tc.sharing)
		}
	}
}
