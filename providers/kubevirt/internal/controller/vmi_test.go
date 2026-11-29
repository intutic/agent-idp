/*
Copyright 2026.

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
	"encoding/base64"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"

	kubevirtv1alpha1 "github.com/intutic/agent-idp/providers/kubevirt/api/v1alpha1"
)

func TestUserData(t *testing.T) {
	ud := UserData(kubevirtv1alpha1.SandboxRequest{User: "NonRoot", Env: map[string]string{
		"B": `say "hi"`, "A": "50%", "SANDBOX_EXEC_RUN_AS": "", "C": "x\ny\u2028z\r- path: /etc/sudoers"}}, "tok\"en")
	if !strings.HasPrefix(ud, "#cloud-config\n") {
		t.Fatalf("not a cloud-config:\n%s", ud)
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(ud), &doc); err != nil {
		t.Fatalf("not YAML: %v\n%s", err, ud)
	}
	if users, ok := doc["users"].([]any); !ok || len(users) != 0 {
		t.Errorf("users %v: the image's default (sudo) user must not be made", doc["users"])
	}
	files, _ := doc["write_files"].([]any)
	if len(files) != 2 {
		t.Fatalf("write_files %v: a caller's value made more files", files)
	}
	decode := func(f any) string {
		m := f.(map[string]any)
		if m["encoding"] != "b64" {
			t.Errorf("%v is not base64-encoded", m["path"])
		}
		raw, err := base64.StdEncoding.DecodeString(m["content"].(string))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	if tok := decode(files[0]); tok != `tok"en` {
		t.Errorf("token %q", tok)
	}
	unit := decode(files[1])
	for _, want := range []string{`Environment="A=50%%"`, `Environment="B=say \"hi\""`, `Environment="C=x\x0ay\xe2\x80\xa8z\x0d- path: /etc/sudoers"`,
		"ExecStart=/usr/local/bin/sandbox-exec serve"} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit lacks %s:\n%s", want, unit)
		}
	}
	runAs := strings.Index(unit, `"SANDBOX_EXEC_RUN_AS=1000"`)
	if runAs < 0 || strings.Count(unit, "SANDBOX_EXEC_RUN_AS") != 1 || runAs < strings.Index(unit, `"C=`) {
		t.Errorf("the platform's RUN_AS must be the only one, after the caller's variables:\n%s", unit)
	}
	var root map[string]any
	if err := yaml.Unmarshal([]byte(UserData(kubevirtv1alpha1.SandboxRequest{User: "Root"}, "t")), &root); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(decode(root["write_files"].([]any)[1]), "RUN_AS") {
		t.Error("a Root sandbox drops to a user")
	}
}

func TestBuildVMI(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = kubevirtv1alpha1.AddToScheme(scheme)
	r := &KubeVirtSandboxReconciler{Scheme: scheme, ExecDisk: testExecDisk}
	mem := resource.MustParse("2Gi")
	sb := &kubevirtv1alpha1.KubeVirtSandbox{ObjectMeta: metav1.ObjectMeta{Name: "nsbx-1", Namespace: "team", UID: "u1"},
		Spec: kubevirtv1alpha1.KubeVirtSandboxSpec{
			Machine: kubevirtv1alpha1.Machine{ContainerDisk: testDisk, CPU: 2, Memory: &mem},
			Sandbox: kubevirtv1alpha1.SandboxRequest{PodLabels: map[string]string{"platform.agentidp.io/sandbox-service": "vm"},
				Resources: &corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2500m")}}}}}
	vmi, err := r.buildVMI(sb)
	if err != nil {
		t.Fatal(err)
	}
	if vmi.GetLabels()["platform.agentidp.io/sandbox-service"] != "vm" || len(vmi.GetOwnerReferences()) != 1 {
		t.Errorf("labels %v owners %v", vmi.GetLabels(), vmi.GetOwnerReferences())
	}
	cores, _, _ := unstructured.NestedInt64(vmi.Object, "spec", "domain", "cpu", "cores")
	memory, _, _ := unstructured.NestedString(vmi.Object, "spec", "domain", "resources", "requests", "memory")
	if cores != 3 || memory != "2Gi" {
		t.Errorf("cores %d memory %s: a 2.5-CPU limit is 3 cores, the template's memory stays", cores, memory)
	}
	vols, _, _ := unstructured.NestedSlice(vmi.Object, "spec", "volumes")
	if img := vols[1].(map[string]any)["containerDisk"].(map[string]any)["image"]; img != testExecDisk {
		t.Errorf("exec disk %v", img)
	}
	if _, found, _ := unstructured.NestedMap(vmi.Object, "spec", "readinessProbe"); found {
		t.Error("a readiness probe comes from the node, which the service's policy may not admit")
	}
}

// Where KubeVirt emulates arm64 guests, each VMI names the CPU hook, and the hook turns libvirt's
// host-passthrough CPU (which needs KVM) into QEMU's max model, keeping the rest of the domain.
func TestEmulatedCPUHook(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = kubevirtv1alpha1.AddToScheme(scheme)
	sb := &kubevirtv1alpha1.KubeVirtSandbox{ObjectMeta: metav1.ObjectMeta{Name: "nsbx-1", Namespace: "team", UID: "u1"},
		Spec: kubevirtv1alpha1.KubeVirtSandboxSpec{Machine: kubevirtv1alpha1.Machine{ContainerDisk: testDisk}}}
	plain, err := (&KubeVirtSandboxReconciler{Scheme: scheme, ExecDisk: testExecDisk}).buildVMI(sb)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := plain.GetAnnotations()[HookSidecarsAnnotation]; ok {
		t.Error("with KVM no hook")
	}
	vmi, err := (&KubeVirtSandboxReconciler{Scheme: scheme, ExecDisk: testExecDisk, EmulatedCPU: true}).buildVMI(sb)
	if err != nil {
		t.Fatal(err)
	}
	var hooks []map[string]any
	if err := json.Unmarshal([]byte(vmi.GetAnnotations()[HookSidecarsAnnotation]), &hooks); err != nil || len(hooks) != 1 {
		t.Fatalf("hooks %v: %v", hooks, err)
	}
	if cm := hooks[0]["configMap"].(map[string]any); cm["name"] != "nsbx-1-cpu-hook" || cm["hookPath"] != "/usr/bin/onDefineDomain" {
		t.Errorf("hook %v", hooks[0])
	}

	run := func(domain string) string {
		t.Helper()
		out, err := exec.Command("sh", "-c", emulatedCPUScript, "onDefineDomain", "--vmi", "{}", "--domain", domain).Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	want := `<domain type="qemu"><cpu mode="custom" match="exact"><model fallback="allow">max</model><topology sockets="1" cores="1"></topology></cpu><devices></devices></domain>`
	if got := run(`<domain type="qemu"><cpu mode="host-passthrough" check="none"><topology sockets="1" cores="1"></topology></cpu><devices></devices></domain>`); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if got := run(`<domain><cpu mode="host-passthrough"/></domain>`); got != `<domain><cpu mode="custom" match="exact"><model fallback="allow">max</model></cpu></domain>` {
		t.Errorf("self-closing: %s", got)
	}
}

func TestVMIStatus(t *testing.T) {
	vmi := func(phase string, ready bool, ip string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{statusField: map[string]any{"phase": phase}}}
		st := "False"
		if ready {
			st = "True"
		}
		_ = unstructured.SetNestedSlice(u.Object, []any{map[string]any{"type": "Ready", statusField: st}}, statusField, "conditions")
		if ip != "" {
			_ = unstructured.SetNestedSlice(u.Object, []any{map[string]any{"name": testNamespace, "ipAddress": ip}}, statusField, "interfaces")
		}
		return u
	}
	if st := vmiStatus(vmi("Running", false, "10.244.1.9")); !st.Ready || st.Address != "10.244.1.9:9000" {
		t.Errorf("running with an address is ready, whatever KubeVirt's Ready condition: %+v", st)
	}
	if st := vmiStatus(vmi("Running", true, "")); st.Ready {
		t.Errorf("running without an address: %+v", st)
	}
	if st := vmiStatus(vmi("Scheduled", false, "10.244.1.9")); st.Ready {
		t.Errorf("not running yet: %+v", st)
	}
	if st := vmiStatus(vmi("Failed", false, "")); st.FailureMessage == "" {
		t.Errorf("failed: %+v", st)
	}
}
