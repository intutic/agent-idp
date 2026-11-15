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
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/gateway"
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
	// An agent-sandbox SandboxClass's RuntimeClass is used as written, whatever runtime says.
	o.RuntimeClassName = "kata-clh"
	for _, runtime := range []string{"", "runc", "gvisor", "kata"} {
		if got := o.runtimeClass(runtime); got == nil || *got != "kata-clh" {
			t.Errorf("with a class, runtime %q: RuntimeClass %v, want kata-clh", runtime, got)
		}
	}
}

func TestBuildNative(t *testing.T) {
	ss := &platformv1beta1.SandboxService{
		ObjectMeta: metav1.ObjectMeta{Name: "h", Namespace: "evals"},
		Spec: platformv1beta1.SandboxServiceSpec{Flavor: platformv1beta1.SandboxServiceFlavorNative, Image: "python:3.12-slim-bookworm",
			Runtime: "gvisor", MaxSandboxes: 4, IdleTTLSeconds: 600,
			Native: &platformv1beta1.SandboxServiceNative{Images: []string{"docker.io/alexgshaw/"}, User: platformv1beta1.SandboxUserRoot,
				Egress: platformv1beta1.SandboxEgressInternet, Gateway: true}},
	}
	objs, err := Build(ss, Options{ServerImage: "server", ExecImage: "exec", GatewayName: "gw", GatewayNamespace: "sys"})
	if err != nil {
		t.Fatal(err)
	}
	pod, _, _ := unstructured.NestedMap(objs.Template.Object, "spec", "podTemplate", "spec")
	sc := pod["securityContext"].(map[string]any)
	if sc["runAsUser"] != int64(0) || sc["runAsNonRoot"] != nil {
		t.Errorf("a Root sandbox's pod security = %v", sc)
	}
	csc := pod["containers"].([]any)[0].(map[string]any)["securityContext"].(map[string]any)
	if csc["allowPrivilegeEscalation"] != false || csc["capabilities"] != nil || csc["privileged"] != nil {
		t.Errorf("a Root sandbox keeps the runtime's default capabilities, never privileged: %v", csc)
	}
	var internet, gw bool
	for _, rule := range objs.SandboxesNetworkPolicy.Spec.Egress {
		for _, to := range rule.To {
			if to.IPBlock != nil && to.IPBlock.CIDR == "0.0.0.0/0" && len(to.IPBlock.Except) == 4 {
				internet = true
			}
			if to.PodSelector != nil && to.PodSelector.MatchLabels[gateway.PodLabelGatewayName] == "gw" &&
				to.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] == "sys" {
				gw = true
			}
		}
	}
	if !gw {
		t.Errorf("native.gateway: no egress to the gateway's pods: %v", objs.SandboxesNetworkPolicy.Spec.Egress)
	}
	if !internet {
		t.Errorf("egress Internet = %v", objs.SandboxesNetworkPolicy.Spec.Egress)
	}
	var sandboxes bool
	for _, r := range objs.Role.Rules {
		if slices.Contains(r.Resources, "sandboxes") && slices.Contains(r.Verbs, "create") && slices.Contains(r.Verbs, "delete") {
			sandboxes = true
		}
	}
	if !sandboxes {
		t.Errorf("a Native server's Role = %v", objs.Role.Rules)
	}
	env := map[string]string{}
	for _, e := range objs.Deployment.Spec.Template.Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	if env["SANDBOX_FLAVOR"] != "Native" || env["SANDBOX_NATIVE_IMAGES"] != "docker.io/alexgshaw/" || env["SANDBOX_DEFAULT_IMAGE"] != ss.Spec.Image {
		t.Errorf("server env = %v", env)
	}
	csc0 := pod["containers"].([]any)[0].(map[string]any)
	if csc0["workingDir"] != nil || !strings.Contains(fmt.Sprint(csc0["env"]), "SANDBOX_EXEC_WORKDIR value:.]") {
		t.Errorf("a Native sandbox runs in its image's WORKDIR: workingDir %v, env %v", csc0["workingDir"], csc0["env"])
	}

	ss.Spec.Native = &platformv1beta1.SandboxServiceNative{User: platformv1beta1.SandboxUserNonRoot}
	objs, _ = Build(ss, Options{ServerImage: "server", ExecImage: "exec"})
	pod, _, _ = unstructured.NestedMap(objs.Template.Object, "spec", "podTemplate", "spec")
	if pod["securityContext"].(map[string]any)["runAsNonRoot"] != true {
		t.Error("a NonRoot sandbox is not runAsNonRoot")
	}
}

// On a Substrate class a Native server makes a template per image: it gets the inputs, with the
// sandboxes' size, user and egress.
func TestBuildNativeOnSubstrate(t *testing.T) {
	ss := &platformv1beta1.SandboxService{
		ObjectMeta: metav1.ObjectMeta{Name: "h", Namespace: "evals"},
		Spec: platformv1beta1.SandboxServiceSpec{Flavor: platformv1beta1.SandboxServiceFlavorNative, Image: "python@sha256:aa",
			MaxSandboxes: 4, IdleTTLSeconds: 600, Native: &platformv1beta1.SandboxServiceNative{User: platformv1beta1.SandboxUserNonRoot}},
	}
	ss.Spec.Native.Gateway = true
	objs, err := Build(ss, Options{ServerImage: "server", ExecImage: "exec", GatewayName: "gw", GatewayNamespace: "sys",
		Substrate: &SubstrateOptions{Template: "t", Native: &NativeActorsConfig{ExecImage: "exec@sha256:bb", WorkerPool: "pool"}}})
	if err != nil {
		t.Fatal(err)
	}
	var cfg NativeActorsConfig
	for _, e := range objs.Deployment.Spec.Template.Spec.Containers[0].Env {
		if e.Name == "SANDBOX_SUBSTRATE_NATIVE" {
			_ = json.Unmarshal([]byte(e.Value), &cfg)
		}
	}
	if cfg != (NativeActorsConfig{ExecImage: "exec@sha256:bb", WorkerPool: "pool", CPU: "1", Memory: "1Gi", RunAs: "65532",
		GatewayHost: "gw.sys.svc.cluster.local"}) {
		t.Errorf("SANDBOX_SUBSTRATE_NATIVE = %+v", cfg)
	}
}
