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
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// externalHarness serves a Native service on an external class; provider plays the provider:
// it marks each new sandbox ready at 10.1.0.5:2222, or fails one whose image it was told to refuse.
func externalHarness(t *testing.T) (*Server, *fakeExec, *httptest.Server, client.Client, *time.Time) {
	t.Helper()
	kube := fake.NewClientBuilder().WithScheme(newScheme()).Build()
	exec := &fakeExec{stdout: "out"}
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	s := &Server{Kube: kube, Exec: exec, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Namespace: ns, Service: "vm",
		MaxSandboxes: 2, IdleTTL: 10 * time.Minute, MaxUpload: 1024, Native: true, DefaultImage: "ubuntu-vm",
		Images: []string{"docker.io/library/"}, Clock: func() time.Time { return now },
		External: &ExternalConfig{APIVersion: "kubevirt.sandbox.agentidp.io/v1alpha1", Kind: "KubeVirtSandbox",
			Spec: map[string]any{"disk": "ubuntu-24.04", "cpu": int64(2)}, ExecImage: "reg/sandbox-exec@sha256:aa",
			TokenSecretName: "vm-sandbox-token", PodLabels: map[string]string{LabelSandboxService: "vm"}, User: "NonRoot"},
		Dial: func(context.Context, string) error { return nil }}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		for ctx.Err() == nil {
			list := &unstructured.UnstructuredList{}
			list.SetGroupVersionKind(s.External.GVK().GroupVersion().WithKind("KubeVirtSandboxList"))
			_ = kube.List(ctx, list, client.InNamespace(ns))
			for i := range list.Items {
				sb := &list.Items[i]
				if _, found, _ := unstructured.NestedFieldNoCopy(sb.Object, "status"); found {
					continue
				}
				if img, _, _ := unstructured.NestedString(sb.Object, "spec", "sandbox", "image"); img != "" {
					_ = unstructured.SetNestedField(sb.Object, "a VM boots a disk, not an image", "status", "failureMessage")
				} else {
					_ = unstructured.SetNestedField(sb.Object, true, "status", "ready")
					_ = unstructured.SetNestedField(sb.Object, "10.1.0.5:2222", "status", "address")
				}
				_ = kube.Update(ctx, sb)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	return s, exec, srv, kube, &now
}

func TestExternalLifecycle(t *testing.T) {
	s, exec, srv, kube, now := externalHarness(t)

	code, out := do(t, http.MethodPost, srv.URL+"/v1/sandboxes", []byte(`{"env":{"TASK":"one"},"ttlSeconds":120}`))
	if code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, out)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(out, &created)
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(s.External.GVK())
	if err := kube.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "nsbx-" + created.ID}, obj); err != nil {
		t.Fatal(err)
	}
	if obj.GetLabels()[LabelNativeSandbox] != "vm" {
		t.Errorf("labels %v", obj.GetLabels())
	}
	if d, _, _ := unstructured.NestedString(obj.Object, "spec", "disk"); d != "ubuntu-24.04" {
		t.Errorf("the template's spec was not copied: %v", obj.Object["spec"])
	}
	sb, _, _ := unstructured.NestedMap(obj.Object, "spec", "sandbox")
	if sb["tokenSecretName"] != "vm-sandbox-token" || sb["execImage"] != "reg/sandbox-exec@sha256:aa" || sb["user"] != "NonRoot" {
		t.Errorf("spec.sandbox %v", sb)
	}
	if _, ok := sb["image"]; ok {
		t.Errorf("the service's own image is not a caller's image: %v", sb)
	}
	if env, _ := sb["env"].(map[string]any); env["TASK"] != "one" {
		t.Errorf("env %v", sb["env"])
	}
	if labels, _ := sb["podLabels"].(map[string]any); labels[LabelSandboxService] != "vm" {
		t.Errorf("podLabels %v", sb["podLabels"])
	}

	code, out = do(t, http.MethodPost, srv.URL+"/v1/sandboxes/"+created.ID+"/exec", []byte(`{"command":"uname -r"}`))
	if code != http.StatusOK {
		t.Fatalf("exec = %d %s", code, out)
	}
	if c := exec.calls[0]; c.addr != "10.1.0.5:2222" {
		t.Errorf("exec went to %s, not the provider's status.address", c.addr)
	}
	code, out = do(t, http.MethodGet, srv.URL+"/v1/sandboxes/"+created.ID, nil)
	if code != http.StatusOK || !strings.Contains(string(out), `"ready":true`) || !strings.Contains(string(out), `"image":"ubuntu-vm"`) {
		t.Errorf("get = %d %s", code, out)
	}

	// Over the limit: one more than maxSandboxes.
	if code, _ := do(t, http.MethodPost, srv.URL+"/v1/sandboxes", nil); code != http.StatusCreated {
		t.Fatalf("second create = %d", code)
	}
	if code, out := do(t, http.MethodPost, srv.URL+"/v1/sandboxes", nil); code != http.StatusTooManyRequests {
		t.Errorf("third create = %d %s", code, out)
	}

	// The exec above reached the daemon: the TTL (120s) counts from then, not from creation.
	if err := kube.Get(context.Background(), client.ObjectKeyFromObject(obj), obj); err != nil {
		t.Fatal(err)
	}
	if obj.GetAnnotations()[annotationReady] == "" {
		t.Fatal("reaching the daemon did not mark the sandbox")
	}
	*now = now.Add(time.Minute)
	if err := s.ReapExternal(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := kube.Get(context.Background(), client.ObjectKeyFromObject(obj), obj); err != nil {
		t.Fatalf("reaped within its TTL: %v", err)
	}
	*now = now.Add(2 * time.Minute)
	if err := s.ReapExternal(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := kube.Get(context.Background(), client.ObjectKeyFromObject(obj), obj); err == nil {
		t.Error("an expired sandbox was not reaped")
	}
}

func TestExternalFailureAndDelete(t *testing.T) {
	_, _, srv, kube, _ := externalHarness(t)
	code, out := do(t, http.MethodPost, srv.URL+"/v1/sandboxes", []byte(`{"image":"python:3.12"}`))
	if code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, out)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(out, &created)
	code, out = do(t, http.MethodPost, srv.URL+"/v1/sandboxes/"+created.ID+"/exec", []byte(`{"command":"true"}`))
	if code != http.StatusServiceUnavailable || !strings.Contains(string(out), "a VM boots a disk") {
		t.Errorf("exec on a failed sandbox = %d %s, want 503 with the provider's reason", code, out)
	}
	if code, _ := do(t, http.MethodDelete, srv.URL+"/v1/sandboxes/"+created.ID, nil); code != http.StatusNoContent {
		t.Fatalf("delete = %d", code)
	}
	list := &unstructured.UnstructuredList{}
	list.SetAPIVersion("kubevirt.sandbox.agentidp.io/v1alpha1")
	list.SetKind("KubeVirtSandboxList")
	_ = kube.List(context.Background(), list, client.InNamespace(ns))
	if len(list.Items) != 0 {
		t.Errorf("%d sandboxes left after delete", len(list.Items))
	}
}

func TestSandboxEnvProblem(t *testing.T) {
	for env, bad := range map[[2]string]bool{
		{"TASK", "one two\tthree"}:       false,
		{"SANDBOX_EXEC_RUN_AS", ""}:      true,
		{"SANDBOX_EXEC_TOKEN_FILE", "x"}: true,
		{"A", "x\ny"}:                    true,
		{"A", "x\ry"}:                    true,
		{"A", "x y"}:                     true,
		{"1A", "x"}:                      true,
	} {
		if got := sandboxEnvProblem(map[string]string{env[0]: env[1]}) != ""; got != bad {
			t.Errorf("%q=%q refused %v, want %v", env[0], env[1], got, bad)
		}
	}
}

func TestExternalReapSparesBootingSandboxes(t *testing.T) {
	s, _, _, kube, now := externalHarness(t)
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(s.External.GVK())
	obj.SetNamespace(ns)
	obj.SetName("nsbx-booting")
	obj.SetLabels(map[string]string{LabelNativeSandbox: "vm"})
	obj.SetCreationTimestamp(metav1.NewTime(*now))
	obj.SetAnnotations(map[string]string{annotationTTL: "60", annotationExpires: now.Add(time.Minute).UTC().Format(time.RFC3339)})
	// Ready as the provider reports it, its daemon not reached yet: still booting for the reaper.
	_ = unstructured.SetNestedField(obj.Object, true, "status", "ready")
	_ = unstructured.SetNestedField(obj.Object, "10.1.0.6:2222", "status", "address")
	if err := kube.Create(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(10 * time.Minute)
	if err := s.ReapExternal(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := kube.Get(context.Background(), client.ObjectKeyFromObject(obj), obj); err != nil {
		t.Fatalf("a sandbox whose daemon was never reached was reaped within its boot allowance: %v", err)
	}
	*now = now.Add(externalBootAllowance)
	if err := s.ReapExternal(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := kube.Get(context.Background(), client.ObjectKeyFromObject(obj), obj); err == nil {
		t.Error("a sandbox never ready was kept past its boot allowance")
	}
}

// A provider reports a machine ready before its daemon answers: the server waits for the daemon.
func TestExternalWaitsForTheDaemon(t *testing.T) {
	s, exec, srv, _, _ := externalHarness(t)
	var dials int
	s.Dial = func(_ context.Context, addr string) error {
		if dials++; dials < 3 || addr != "10.1.0.5:2222" {
			return errors.New("connection refused")
		}
		return nil
	}
	code, out := do(t, http.MethodPost, srv.URL+"/v1/sandboxes", nil)
	if code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, out)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(out, &created)
	code, out = do(t, http.MethodPost, srv.URL+"/v1/sandboxes/"+created.ID+"/exec", []byte(`{"command":"true"}`))
	if code != http.StatusOK || dials != 3 || len(exec.calls) != 1 {
		t.Errorf("exec = %d %s after %d dials, %d calls", code, out, dials, len(exec.calls))
	}
	// Known now: a second command does not wait again.
	if code, _ := do(t, http.MethodPost, srv.URL+"/v1/sandboxes/"+created.ID+"/exec", []byte(`{"command":"true"}`)); code != http.StatusOK || dials != 3 {
		t.Errorf("second exec = %d after %d dials", code, dials)
	}
}
