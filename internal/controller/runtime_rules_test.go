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
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestCRIOWithoutGVisor(t *testing.T) {
	node := func(rt string) corev1.Node {
		return corev1.Node{Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{ContainerRuntimeVersion: rt}}}
	}
	for name, tc := range map[string]struct {
		nodes []corev1.Node
		want  bool
	}{
		"no nodes":                     {nil, false},
		"containerd":                   {[]corev1.Node{node("containerd://2.1.4")}, false},
		"OKD 4.22's CRI-O":             {[]corev1.Node{node("cri-o://1.35.1-2.rhaos4.22.git1d2")}, true},
		"CRI-O 1.37":                   {[]corev1.Node{node("cri-o://1.37.0")}, false},
		"one CRI-O 1.35, one 1.37":     {[]corev1.Node{node("cri-o://1.35.1"), node("cri-o://1.37.2")}, false},
		"CRI-O 1.35 beside containerd": {[]corev1.Node{node("cri-o://1.35.1"), node("containerd://2.1.4")}, false},
		"an unreadable CRI-O version":  {[]corev1.Node{node("cri-o://dev")}, false},
	} {
		if _, got := crioWithoutGVisor(tc.nodes); got != tc.want {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}
