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

package conformance

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	nodev1 "k8s.io/api/node/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

// sandboxPod is a pod as pkg/sandbox renders it.
func sandboxPod() *corev1.Pod {
	locked := &corev1.SecurityContext{AllowPrivilegeEscalation: ptr.To(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "team-a",
			Labels: map[string]string{"agents.x-k8s.io/sandbox-template-ref-hash": "abc", "agents.x-k8s.io/claim-uid": "u1"}},
		Spec: corev1.PodSpec{
			RuntimeClassName:             ptr.To("gvisor"),
			AutomountServiceAccountToken: ptr.To(false),
			SecurityContext:              &corev1.PodSecurityContext{RunAsNonRoot: ptr.To(true)},
			Containers: []corev1.Container{
				{Name: HarnessContainer, SecurityContext: locked, Env: []corev1.EnvVar{
					{Name: "AGENTIDP_MODEL_BASE_URL", Value: "http://localhost:4000/v1"}, {Name: "TOOL_FS_TOOLS", Value: "read"}}},
				{Name: "guardian", SecurityContext: locked, Env: []corev1.EnvVar{{Name: "GUARDIAN_UPSTREAM_API_KEY",
					ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "k"}, Key: "api-key"}}}}},
			},
		},
	}
}

func TestPodPosture(t *testing.T) {
	cs := fake.NewClientset(&nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "gvisor"}, Handler: "runsc"},
		&nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "plain"}, Handler: "runc"})
	ctx := context.Background()
	pod := sandboxPod()
	if ok, d := sandboxRuntime(ctx, cs, pod); !ok {
		t.Errorf("gVisor: %s", d)
	}
	if ok, d := noServiceAccountToken(pod); !ok {
		t.Errorf("token: %s", d)
	}
	if ok, d := leastPrivilege(pod); !ok {
		t.Errorf("privilege: %s", d)
	}
	if ok, d := noCredentials(pod); !ok {
		t.Errorf("credentials (the guardian's key is the platform's, not the harness's): %s", d)
	}

	pod.Spec.RuntimeClassName = ptr.To("plain")
	if ok, _ := sandboxRuntime(ctx, cs, pod); ok {
		t.Error("runc passed as a sandboxing runtime")
	}
	pod.Spec.RuntimeClassName = nil
	if ok, _ := sandboxRuntime(ctx, cs, pod); ok {
		t.Error("no runtime class passed")
	}
	pod.Spec.AutomountServiceAccountToken = nil
	if ok, _ := noServiceAccountToken(pod); ok {
		t.Error("an automounted token passed")
	}
	pod.Spec.SecurityContext = nil
	pod.Spec.Containers[1].SecurityContext = &corev1.SecurityContext{
		Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}, Add: []corev1.Capability{"NET_ADMIN"}}}
	ok, d := leastPrivilege(pod)
	for _, want := range []string{"harness: may run as root", "guardian: privilege escalation allowed", "guardian: adds capabilities"} {
		if ok || !strings.Contains(d, want) {
			t.Errorf("privilege: %q lacks %q", d, want)
		}
	}
	pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{Name: "OPENAI_API_KEY", Value: "sk-x"})
	pod.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "keys"}}}}
	if ok, d := noCredentials(pod); ok || !strings.Contains(d, "OPENAI_API_KEY") || !strings.Contains(d, "Secret keys") {
		t.Errorf("credentials: %v %q", ok, d)
	}
}

func TestProbeLabels(t *testing.T) {
	pod := sandboxPod()
	policy := func(name string, sel metav1.LabelSelector) *networkingv1.NetworkPolicy {
		return &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team-a"}, Spec: networkingv1.NetworkPolicySpec{PodSelector: sel}}
	}
	cs := fake.NewClientset(
		policy("default-deny", metav1.LabelSelector{}),
		policy("agent", metav1.LabelSelector{MatchLabels: map[string]string{"agents.x-k8s.io/sandbox-template-ref-hash": "abc"}}),
		policy("other-agent", metav1.LabelSelector{MatchLabels: map[string]string{"agents.x-k8s.io/sandbox-template-ref-hash": "def"}}),
		policy("not-workers", metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
			{Key: "ate.dev/worker-pool", Operator: metav1.LabelSelectorOpDoesNotExist}}}),
	)
	got, err := probeLabels(context.Background(), cs, pod)
	if err != nil {
		t.Fatal(err)
	}
	// Only what the policies select by: the claim's uid would tie the probe to the sandbox.
	if len(got) != 1 || got["agents.x-k8s.io/sandbox-template-ref-hash"] != "abc" {
		t.Errorf("labels = %v", got)
	}
}
