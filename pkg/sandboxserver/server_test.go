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
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/intutic/agent-idp/pkg/sandbox"
	"github.com/intutic/agent-idp/pkg/sandboxexec"
)

const (
	ns     = "tf"
	sbID   = "acme.6f1d2c6e-0000-4000-8000-00000000a1d9"
	claimN = "sbx-6f1d2c6e-0000-4000-8000-00000000a1d9"
)

// call is one call the fake daemon got.
type call struct {
	addr   string
	req    sandboxexec.ExecRequest
	upload string // the upload's path, when it was one
	body   string
}

type fakeExec struct {
	mu        sync.Mutex
	calls     []call
	stdout    string
	stderr    string
	code      int
	uploadErr error
	files     map[string]string // path -> content, what Download answers
}

func (f *fakeExec) Exec(_ context.Context, addr string, req sandboxexec.ExecRequest) (sandboxexec.ExecResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, call{addr: addr, req: req})
	f.mu.Unlock()
	return sandboxexec.ExecResult{ExitCode: f.code, Stdout: f.stdout, Stderr: f.stderr}, nil
}

func (f *fakeExec) Download(_ context.Context, addr, path string) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	content, ok := f.files[path]
	if !ok {
		return nil, &DaemonError{Status: http.StatusNotFound, Msg: "no such file"}
	}
	return io.NopCloser(strings.NewReader(content)), nil
}

func (f *fakeExec) Upload(_ context.Context, addr, path string, body io.Reader) error {
	raw, _ := io.ReadAll(body)
	f.mu.Lock()
	f.calls = append(f.calls, call{addr: addr, upload: path, body: string(raw)})
	f.mu.Unlock()
	return f.uploadErr
}

func newScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = corev1.AddToScheme(s)
	return s
}

type harness struct {
	srv  *Server
	kube client.Client
	exec *fakeExec
	http *httptest.Server
}

// newHarness serves a SandboxService; started makes every claim it creates Ready with a pod.
func newHarness(t *testing.T, started bool) *harness {
	t.Helper()
	kube := fake.NewClientBuilder().WithScheme(newScheme()).Build()
	h := &harness{kube: kube, exec: &fakeExec{stdout: "/workspace\n"}}
	h.srv = &Server{Kube: kube, Exec: h.exec, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Namespace: ns,
		Service: "tf-sandboxes", WarmPool: "tf-sandboxes", Tenant: "acme", MaxSandboxes: 2, IdleTTL: 30 * time.Minute, MaxUpload: 1024}
	h.http = httptest.NewServer(h.srv.Handler())
	t.Cleanup(h.http.Close)
	if started {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go h.startClaims(ctx)
	}
	return h
}

// startClaims plays agent-sandbox: each new claim becomes Ready, with a running pod.
func (h *harness) startClaims(ctx context.Context) {
	seen := map[string]bool{}
	for ctx.Err() == nil {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(sandbox.SandboxClaimGVK.GroupVersion().WithKind("SandboxClaimList"))
		_ = h.kube.List(ctx, list, client.InNamespace(ns))
		for i := range list.Items {
			c := &list.Items[i]
			if seen[c.GetName()] {
				continue
			}
			seen[c.GetName()] = true
			uid := types.UID("uid-" + c.GetName())
			c.SetUID(uid)
			_ = unstructured.SetNestedSlice(c.Object, []any{map[string]any{"type": "Ready", "status": "True"}}, "status", "conditions")
			_ = h.kube.Update(ctx, c)
			_ = h.kube.Create(ctx, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: c.GetName(), Namespace: ns, Labels: map[string]string{sandbox.ClaimUIDLabel: string(uid)}},
				Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.7"},
			})
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (h *harness) post(t *testing.T, path, contentType string, body []byte) (int, map[string]any) {
	t.Helper()
	resp, err := http.Post(h.http.URL+path, contentType, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (h *harness) exec_(t *testing.T, req map[string]any) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(req)
	return h.post(t, "/exec", "application/json", raw)
}

func TestExecCreatesTheSandboxAndRunsTheCommand(t *testing.T) {
	h := newHarness(t, true)
	st, out := h.exec_(t, map[string]any{"sandbox_id": sbID, "command": `printf '%s\n' "$(pwd)"`, "cwd": "uploads",
		"env": map[string]string{"PATH": "mcp-client/bin:/usr/bin", "A": "1"}, "timeout": 30})
	if st != http.StatusOK || out["success"] != true {
		t.Fatalf("exec = %d %v", st, out)
	}
	resp := out["response"].(map[string]any)
	if resp["exitCode"] != float64(0) || resp["result"] != "/workspace\n" {
		t.Errorf("response = %v", resp)
	}
	claim := &unstructured.Unstructured{}
	claim.SetGroupVersionKind(sandbox.SandboxClaimGVK)
	if err := h.kube.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: claimN}, claim); err != nil {
		t.Fatal(err)
	}
	if claim.GetLabels()[LabelSandboxService] != "tf-sandboxes" || claim.GetAnnotations()[AnnotationSandboxID] != sbID {
		t.Errorf("claim metadata = %v %v", claim.GetLabels(), claim.GetAnnotations())
	}
	if pool, _, _ := unstructured.NestedString(claim.Object, "spec", "warmPoolRef", "name"); pool != "tf-sandboxes" {
		t.Errorf("warm pool = %q", pool)
	}
	if policy, _, _ := unstructured.NestedString(claim.Object, "spec", "lifecycle", "shutdownPolicy"); policy != "Delete" {
		t.Errorf("shutdownPolicy = %q", policy)
	}
	c := h.exec.calls[0]
	want := sandboxexec.ExecRequest{Argv: []string{"sh", "-c", `printf '%s\n' "$(pwd)"`}, Cwd: "uploads",
		Env: map[string]string{"PATH": "mcp-client/bin:/usr/bin", "A": "1"}, TimeoutSeconds: 30}
	if c.addr != "10.0.0.7:9000" || !reflect.DeepEqual(c.req, want) {
		t.Errorf("daemon call = %+v, want %+v at 10.0.0.7:9000", c, want)
	}
}

func TestExecReportsTheExitCode(t *testing.T) {
	h := newHarness(t, true)
	h.exec.stdout, h.exec.stderr, h.exec.code = "partial\n", "stat: no such file\n", 1
	st, out := h.exec_(t, map[string]any{"sandbox_id": sbID, "command": "stat x"})
	resp := out["response"].(map[string]any)
	// stdout then stderr, never interleaved: TrueForge base64-decodes a download from this.
	if st != http.StatusOK || out["success"] != true || resp["exitCode"] != float64(1) || resp["result"] != "partial\nstat: no such file\n" {
		t.Errorf("exec = %d %v", st, out)
	}
	if got := h.exec.calls[0].req; got.Cwd != "" || got.TimeoutSeconds != 60 {
		t.Errorf("default cwd and timeout: %+v", got)
	}
}

func TestExecRefusesAnotherTenantsSandbox(t *testing.T) {
	h := newHarness(t, true)
	for id, want := range map[string]int{
		"other.6f1d2c6e-0000-4000-8000-00000000a1d9": http.StatusForbidden,
		"acme-6f1d2c6e-0000-4000-8000-00000000a1d9":  http.StatusForbidden,
		"acme.not-a-uuid": http.StatusBadRequest,
		"acme.../../x":    http.StatusBadRequest,
	} {
		st, out := h.exec_(t, map[string]any{"sandbox_id": id, "command": "id"})
		if st != want || out["success"] != false {
			t.Errorf("%s: %d %v, want %d", id, st, out, want)
		}
	}
	if len(h.exec.calls) != 0 {
		t.Error("a refused command ran")
	}
	if st, _ := h.exec_(t, map[string]any{"sandbox_id": sbID, "command": "id", "env": map[string]string{"A B": "x"}}); st != http.StatusBadRequest {
		t.Errorf("a malformed env name = %d", st)
	}
}

func TestExecRefusesAClaimOfAnotherService(t *testing.T) {
	h := newHarness(t, true)
	other, _ := sandbox.BuildNamedClaim(ns, claimN, "pool", map[string]string{LabelSandboxService: "someone-else"})
	if err := h.kube.Create(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	if st, _ := h.exec_(t, map[string]any{"sandbox_id": sbID, "command": "id"}); st != http.StatusForbidden {
		t.Errorf("exec = %d, want 403", st)
	}
}

func TestMaxSandboxes(t *testing.T) {
	h := newHarness(t, true)
	for i, id := range []string{
		"acme.00000000-0000-4000-8000-000000000001", "acme.00000000-0000-4000-8000-000000000002",
	} {
		if st, out := h.exec_(t, map[string]any{"sandbox_id": id, "command": "true"}); st != http.StatusOK {
			t.Fatalf("sandbox %d: %d %v", i, st, out)
		}
	}
	st, out := h.exec_(t, map[string]any{"sandbox_id": "acme.00000000-0000-4000-8000-000000000003", "command": "true"})
	if st != http.StatusTooManyRequests || !strings.Contains(out["error"].(string), "at most 2") {
		t.Errorf("a third sandbox = %d %v", st, out)
	}
	if st, _ := h.exec_(t, map[string]any{"sandbox_id": "acme.00000000-0000-4000-8000-000000000001", "command": "true"}); st != http.StatusOK {
		t.Errorf("an existing sandbox past the limit = %d", st)
	}
}

func TestUpload(t *testing.T) {
	h := newHarness(t, true)
	st, out := h.post(t, "/files/upload?sandbox_id="+sbID+"&path=uploads/a.txt", "application/octet-stream", []byte("hello"))
	if st != http.StatusOK || out["success"] != true {
		t.Fatalf("upload = %d %v", st, out)
	}
	if c := h.exec.calls[0]; c.upload != "uploads/a.txt" || c.body != "hello" || c.addr != "10.0.0.7:9000" {
		t.Errorf("upload = %+v", c)
	}
	h.exec.uploadErr = &DaemonError{Status: http.StatusBadRequest, Msg: "bad path"}
	st, out = h.post(t, "/files/upload?sandbox_id="+sbID+"&path=x", "application/octet-stream", []byte("x"))
	if st != http.StatusBadRequest || out["success"] != false {
		t.Errorf("a refused upload = %d %v", st, out)
	}
	h.exec.uploadErr = nil
	if st, _ := h.post(t, "/files/upload?sandbox_id="+sbID+"&path=../etc/passwd", "application/octet-stream", []byte("x")); st != http.StatusBadRequest {
		t.Errorf("a traversing path = %d", st)
	}
	big := bytes.Repeat([]byte("x"), 2048)
	if st, _ := h.post(t, "/files/upload?sandbox_id="+sbID+"&path=big", "application/octet-stream", big); st != http.StatusRequestEntityTooLarge {
		t.Errorf("an oversized file = %d", st)
	}
	other := "other." + strings.TrimPrefix(sbID, "acme.")
	if st, _ := h.post(t, "/files/upload?sandbox_id="+other+"&path=a", "application/octet-stream", []byte("x")); st != http.StatusForbidden {
		t.Errorf("another tenant's sandbox = %d", st)
	}
}

func TestASandboxThatNeverStartsAnswers503(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out readyWait")
	}
	h := newHarness(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := h.srv.ensure(ctx, claimN, sbID)
	if err == nil || !strings.Contains(err.Error(), "did not start") {
		t.Errorf("ensure = %v", err)
	}
}

type fakeTokens map[string]string // token -> subject

func (f fakeTokens) Verify(_ context.Context, token string) (string, error) {
	if sub, ok := f[token]; ok {
		return sub, nil
	}
	return "", errors.New("invalid token")
}

func TestAuthentication(t *testing.T) {
	h := newHarness(t, true)
	h.srv.Auth = &Authenticator{APIKeys: []string{"key-1"},
		ServiceAccounts: map[string]bool{"system:serviceaccount:trueforge:forge": true},
		Tokens:          fakeTokens{"sa-ok": "system:serviceaccount:trueforge:forge", "sa-other": "system:serviceaccount:x:y"}}
	h.http.Config.Handler = h.srv.Handler()
	body := `{"sandbox_id":"` + sbID + `","command":"true"}`
	for bearer, want := range map[string]int{"": 401, "wrong": 401, "sa-other": 401, "key-1": 200, "sa-ok": 200} {
		req, _ := http.NewRequest(http.MethodPost, h.http.URL+"/exec", strings.NewReader(body))
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("bearer %q: %d, want %d", bearer, resp.StatusCode, want)
		}
	}
	if (&Authenticator{}).Required() || (*Authenticator)(nil).Required() {
		t.Error("an empty authenticator requires a credential")
	}
}

// A sandbox in steady use must not expire between bumps when its idle TTL is near a minute.
func TestBumpKeepsAShortTTLSandboxAlive(t *testing.T) {
	kube := fake.NewClientBuilder().WithScheme(newScheme()).Build()
	now := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	s := &Server{Kube: kube, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Namespace: ns, IdleTTL: time.Minute,
		Clock: func() time.Time { return now }}
	claim := &unstructured.Unstructured{}
	claim.SetGroupVersionKind(sandbox.SandboxClaimGVK)
	claim.SetNamespace(ns)
	claim.SetName("c")
	if err := kube.Create(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
	deadline := func() time.Time {
		got := &unstructured.Unstructured{}
		got.SetGroupVersionKind(sandbox.SandboxClaimGVK)
		_ = kube.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "c"}, got)
		v, _, _ := unstructured.NestedString(got.Object, "spec", "lifecycle", "shutdownTime")
		at, _ := time.Parse(time.RFC3339, v)
		return at
	}
	for range 12 { // a command every 10s for two minutes
		s.bump(context.Background(), "c")
		if !deadline().After(now) {
			t.Fatalf("at %s the deadline %s has passed while the sandbox is in use", now, deadline())
		}
		now = now.Add(10 * time.Second)
	}
}
