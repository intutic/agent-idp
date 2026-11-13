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

package sandboxserver

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestIDs(t *testing.T) {
	fixed := Options{}.ids(&corev1.PodSecurityContext{}, true)
	if *fixed.RunAsUser != sandboxUID || *fixed.FSGroup != sandboxUID {
		t.Errorf("by default sandboxes run as %d: %+v", sandboxUID, fixed)
	}
	if noFS := (Options{}).ids(&corev1.PodSecurityContext{}, false); noFS.FSGroup != nil {
		t.Error("fsGroup only where asked")
	}
	assigned := Options{AssignedIDs: true}.ids(&corev1.PodSecurityContext{}, true)
	if assigned.RunAsUser != nil || assigned.RunAsGroup != nil || assigned.FSGroup != nil {
		t.Errorf("where the cluster assigns IDs none is fixed: %+v", assigned)
	}
}

func TestRuntimeClass(t *testing.T) {
	o := Options{RuntimeClassNames: map[string]string{"kata": "kata-qemu-runtime-rs"}}
	for runtime, want := range map[string]string{"": "", "runc": "", "gvisor": "gvisor", "kata": "kata-qemu-runtime-rs"} {
		got := o.runtimeClass(runtime)
		if (got == nil) != (want == "") || (got != nil && *got != want) {
			t.Errorf("runtime %q: RuntimeClass %v, want %q", runtime, got, want)
		}
	}
}
