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
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/intutic/agent-idp/pkg/sandbox"
)

func TestFullImageName(t *testing.T) {
	for in, want := range map[string]string{
		"python:3.12":                        "docker.io/library/python:3.12",
		"alexgshaw/adaptive:20251031":        "docker.io/alexgshaw/adaptive:20251031",
		"ghcr.io/org/img:1":                  "ghcr.io/org/img:1",
		"localhost:5001/x@sha256:ab":         "localhost:5001/x@sha256:ab",
		"localhost/x":                        "localhost/x",
		"registry.example:5000/team/task:v1": "registry.example:5000/team/task:v1",
	} {
		if got := FullImageName(in); got != want {
			t.Errorf("FullImageName(%q) = %q, want %q", in, got, want)
		}
	}
}

// nativeHarness serves a Native service whose template exists; started plays agent-sandbox,
// making each new Sandbox Ready with a pod IP.
func nativeHarness(t *testing.T) (*fakeExec, *httptest.Server, client.Client) {
	t.Helper()
	tmpl := &unstructured.Unstructured{}
	tmpl.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
	tmpl.SetNamespace(ns)
	tmpl.SetName("h-sandboxes")
	_ = unstructured.SetNestedMap(tmpl.Object, map[string]any{
		"metadata": map[string]any{"labels": map[string]any{LabelSandboxService: "h"}},
		"spec": map[string]any{"containers": []any{map[string]any{"name": ContainerName, "image": "python:3.12-slim-bookworm",
			"env": []any{map[string]any{"name": "HOME", "value": Workdir}}}}},
	}, "spec", "podTemplate")
	kube := fake.NewClientBuilder().WithScheme(newScheme()).WithObjects(tmpl).Build()
	exec := &fakeExec{stdout: "out", stderr: "err", files: map[string]string{"logs/reward.txt": "1"}}
	s := &Server{Kube: kube, Exec: exec, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Namespace: ns, Service: "h",
		WarmPool: "h-sandboxes", MaxSandboxes: 2, IdleTTL: 10 * time.Minute, MaxUpload: 1024,
		Native: true, DefaultImage: "python:3.12-slim-bookworm", Images: []string{"docker.io/alexgshaw/", "localhost:5001/tasks/"}}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		for ctx.Err() == nil {
			list := &unstructured.UnstructuredList{}
			list.SetGroupVersionKind(sandbox.SandboxGVK.GroupVersion().WithKind("SandboxList"))
			_ = kube.List(ctx, list, client.InNamespace(ns))
			for i := range list.Items {
				sb := &list.Items[i]
				if ips, _, _ := unstructured.NestedStringSlice(sb.Object, "status", "podIPs"); len(ips) > 0 {
					continue
				}
				_ = unstructured.SetNestedSlice(sb.Object, []any{map[string]any{"type": "Ready", "status": "True"}}, "status", "conditions")
				_ = unstructured.SetNestedStringSlice(sb.Object, []string{"10.0.0.9"}, "status", "podIPs")
				_ = kube.Update(ctx, sb)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	return exec, srv, kube
}

func do(t *testing.T, method, url string, body []byte) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, url, bytes.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func TestNativeLifecycle(t *testing.T) {
	exec, srv, kube := nativeHarness(t)

	code, out := do(t, http.MethodPost, srv.URL+"/v1/sandboxes", []byte(`{"image":"alexgshaw/adaptive:20251031","env":{"TASK":"one"},"ttlSeconds":120}`))
	if code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, out)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(out, &created)

	sb := &unstructured.Unstructured{}
	sb.SetGroupVersionKind(sandbox.SandboxGVK)
	if err := kube.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "nsbx-" + created.ID}, sb); err != nil {
		t.Fatal(err)
	}
	if sb.GetLabels()[LabelNativeSandbox] != "h" {
		t.Errorf("labels = %v", sb.GetLabels())
	}
	if p, _, _ := unstructured.NestedString(sb.Object, "spec", "shutdownPolicy"); p != "Delete" {
		t.Errorf("shutdownPolicy = %q: a Sandbox defaults to Retain", p)
	}
	containers, _, _ := unstructured.NestedSlice(sb.Object, "spec", "podTemplate", "spec", "containers")
	c := containers[0].(map[string]any)
	if c["image"] != "alexgshaw/adaptive:20251031" || len(c["env"].([]any)) != 2 {
		t.Errorf("container = %v", c)
	}
	if lbl, _, _ := unstructured.NestedString(sb.Object, "spec", "podTemplate", "metadata", "labels", LabelSandboxService); lbl != "h" {
		t.Error("the pod lost the service's label, which its NetworkPolicies select on")
	}

	code, out = do(t, http.MethodPost, srv.URL+"/v1/sandboxes/"+created.ID+"/exec", []byte(`{"command":"echo hi","timeoutSeconds":30}`))
	var res struct {
		ExitCode       int
		Stdout, Stderr string
	}
	_ = json.Unmarshal(out, &res)
	if code != http.StatusOK || res.Stdout != "out" || res.Stderr != "err" {
		t.Errorf("exec = %d %s", code, out)
	}
	if exec.calls[0].addr != "10.0.0.9:9000" {
		t.Errorf("daemon address = %q", exec.calls[0].addr)
	}
	if code, out = do(t, http.MethodPut, srv.URL+"/v1/sandboxes/"+created.ID+"/files?path=tests/test.sh", []byte("#!/bin/sh")); code != http.StatusNoContent {
		t.Errorf("put = %d %s", code, out)
	}
	if code, out = do(t, http.MethodGet, srv.URL+"/v1/sandboxes/"+created.ID+"/files?path=logs/reward.txt", nil); code != http.StatusOK || string(out) != "1" {
		t.Errorf("get file = %d %q", code, out)
	}
	if code, _ = do(t, http.MethodGet, srv.URL+"/v1/sandboxes/"+created.ID+"/files?path=../etc/passwd", nil); code != http.StatusBadRequest {
		t.Errorf("traversal = %d", code)
	}
	if code, out = do(t, http.MethodGet, srv.URL+"/v1/sandboxes/"+created.ID, nil); code != http.StatusOK || !bytes.Contains(out, []byte(`"ready":true`)) {
		t.Errorf("get = %d %s", code, out)
	}
	if code, _ = do(t, http.MethodDelete, srv.URL+"/v1/sandboxes/"+created.ID, nil); code != http.StatusNoContent {
		t.Errorf("delete = %d", code)
	}
	if code, _ = do(t, http.MethodGet, srv.URL+"/v1/sandboxes/"+created.ID, nil); code != http.StatusNotFound {
		t.Errorf("get after delete = %d", code)
	}
}

func TestNativeRefusals(t *testing.T) {
	_, srv, _ := nativeHarness(t)
	if code, out := do(t, http.MethodPost, srv.URL+"/v1/sandboxes", []byte(`{"image":"evil.example/miner:1"}`)); code != http.StatusForbidden {
		t.Errorf("an image outside the prefixes = %d %s", code, out)
	}
	if code, _ := do(t, http.MethodPost, srv.URL+"/v1/sandboxes", []byte(`{"env":{"1BAD":"x"}}`)); code != http.StatusBadRequest {
		t.Errorf("a bad env name = %d", code)
	}
	for range 2 {
		if code, out := do(t, http.MethodPost, srv.URL+"/v1/sandboxes", []byte(`{}`)); code != http.StatusCreated {
			t.Fatalf("create with the default image = %d %s", code, out)
		}
	}
	if code, _ := do(t, http.MethodPost, srv.URL+"/v1/sandboxes", []byte(`{}`)); code != http.StatusTooManyRequests {
		t.Errorf("one past maxSandboxes = %d", code)
	}
	if code, _ := do(t, http.MethodPost, srv.URL+"/v1/sandboxes/not-a-uuid/exec", []byte(`{"command":"id"}`)); code != http.StatusBadRequest {
		t.Errorf("a bad id = %d", code)
	}
	unknown := srv.URL + "/v1/sandboxes/0b6a7d0e-1c2d-4e3f-8a9b-0c1d2e3f4a5b/exec"
	if code, _ := do(t, http.MethodPost, unknown, []byte(`{"command":"id"}`)); code != http.StatusNotFound {
		t.Errorf("an unknown sandbox = %d", code)
	}
	if code, _ := do(t, http.MethodPost, srv.URL+"/exec", []byte(`{}`)); code != http.StatusNotFound && code != http.StatusMethodNotAllowed {
		t.Errorf("TrueForge's route on a Native service = %d", code)
	}
}

// A Docker sandbox (native.docker) is refused where the service does not allow one, and otherwise
// runs privileged, labelled for the admission policy that admits it only under a VM RuntimeClass.
func TestNativeDockerSandbox(t *testing.T) {
	_, srv, kube := nativeHarness(t)
	resp, err := http.Post(srv.URL+"/v1/sandboxes", "application/json", bytes.NewBufferString(`{"image":"docker.io/alexgshaw/dind:1","docker":true}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("docker sandbox on a service without native.docker: status %d, want 403", resp.StatusCode)
	}

	s := &Server{Kube: kube, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Namespace: ns, Service: "h",
		WarmPool: "h-sandboxes", MaxSandboxes: 2, IdleTTL: time.Minute, Native: true, Docker: true}
	const id = "0b8f4c1e-8a3e-4c55-9f0a-7d2f3c1b9a10"
	if err := s.nativeMake(context.Background(), id, "docker.io/alexgshaw/dind:1", nil, time.Minute, true); err != nil {
		t.Fatal(err)
	}
	name, _ := nativeName(id)
	sb := &unstructured.Unstructured{}
	sb.SetGroupVersionKind(sandbox.SandboxGVK)
	if err := kube.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, sb); err != nil {
		t.Fatal(err)
	}
	labels, _, _ := unstructured.NestedStringMap(sb.Object, "spec", "podTemplate", "metadata", "labels")
	if labels[LabelDockerSandbox] != "true" || labels[LabelSandboxService] != "h" {
		t.Errorf("pod labels = %v, want the service's and %s", labels, LabelDockerSandbox)
	}
	containers, _, _ := unstructured.NestedSlice(sb.Object, "spec", "podTemplate", "spec", "containers")
	sc, _ := containers[0].(map[string]any)["securityContext"].(map[string]any)
	if sc["privileged"] != true {
		t.Errorf("securityContext = %v, want privileged", sc)
	}
}
