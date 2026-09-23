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
