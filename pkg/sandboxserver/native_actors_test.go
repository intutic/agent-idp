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
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/intutic/agent-idp/pkg/substrate/ateapipb"
)

// fakeNativeControl adds the template and egress calls a Native server makes to fakeControl.
type fakeNativeControl struct {
	*fakeControl
	templates map[string]*ateapipb.ActorTemplate
	egress    map[string][]*ateapipb.EgressRule
}

// egressTie is Substrate's admission rule for an egress policy: two rules on the same hostname
// pattern tie when they name the same port, or both take all ports, whatever their protocols.
func egressTie(rules []*ateapipb.EgressRule) error {
	type key struct {
		host string
		port int32 // -1: all ports
	}
	seen := map[key]bool{}
	for _, r := range rules {
		var hosts []string
		var ports *ateapipb.Ports
		switch {
		case r.GetHttp() != nil:
			hosts, ports = r.GetHttp().GetHostnames(), r.GetHttp().GetPorts()
		case r.GetTlsPassthrough() != nil:
			hosts, ports = r.GetTlsPassthrough().GetHostnames(), r.GetTlsPassthrough().GetPorts()
		}
		nums := ports.GetNumbers()
		if ports.GetAll() != nil {
			nums = []int32{-1}
		}
		for _, h := range hosts {
			for _, n := range nums {
				if seen[key{h, n}] {
					return status.Errorf(codes.InvalidArgument, "%q ties with another rule on port %d", h, n)
				}
				seen[key{h, n}] = true
			}
		}
	}
	return nil
}

func (f *fakeNativeControl) CreateActorTemplate(_ context.Context, in *ateapipb.CreateActorTemplateRequest,
	_ ...grpc.CallOption) (*ateapipb.ActorTemplate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name := in.GetActorTemplate().GetMetadata().GetName()
	if _, ok := f.templates[name]; ok {
		return nil, status.Error(codes.AlreadyExists, "exists")
	}
	f.templates[name] = in.GetActorTemplate()
	return in.GetActorTemplate(), nil
}

func (f *fakeNativeControl) GetActorTemplate(_ context.Context, in *ateapipb.GetActorTemplateRequest, _ ...grpc.CallOption) (*ateapipb.ActorTemplate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t, ok := f.templates[in.GetActorTemplate().GetName()]; ok {
		return t, nil
	}
	return nil, status.Error(codes.NotFound, "no template")
}

func (f *fakeNativeControl) CreateActorEgressPolicy(_ context.Context, in *ateapipb.CreateActorEgressPolicyRequest,
	_ ...grpc.CallOption) (*ateapipb.EgressPolicy, error) {
	if err := egressTie(in.GetEgressPolicy().GetRules()); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.egress[in.GetActor().GetName()] = in.GetEgressPolicy().GetRules()
	return in.GetEgressPolicy(), nil
}

const (
	pinnedTask = "docker.io/library/python@sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	pinnedBase = "docker.io/library/busybox@sha256:" + "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
)

func TestNativeOnSubstrate(t *testing.T) {
	api := &fakeNativeControl{fakeControl: &fakeControl{actors: map[string]*ateapipb.Actor{}},
		templates: map[string]*ateapipb.ActorTemplate{}, egress: map[string][]*ateapipb.EgressRule{}}
	cfg := NativeActorsConfig{ExecImage: "exec@sha256:bb", WorkerPool: "pool", CPU: "2", Memory: "3Gi", RunAs: "65532",
		Internet: true, GatewayHost: "gw.sys.svc.cluster.local"}
	native, err := cfg.Actors("ns", "h", "t0k")
	if err != nil {
		t.Fatal(err)
	}
	exec := &fakeExec{stdout: "out", files: map[string]string{"logs/reward.txt": "1"}}
	s := &Server{Exec: exec, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Namespace: "ns", Service: "h",
		MaxSandboxes: 2, IdleTTL: 10 * time.Minute, MaxUpload: 1024, Native: true, DefaultImage: pinnedBase,
		Images: []string{"docker.io/library/python"},
		Actors: &ActorSandboxes{API: api, Atespace: "ns", Service: "h", MaxSandboxes: 2, IdleTTL: 10 * time.Minute,
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Native: native}}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	code, out := do(t, http.MethodPost, srv.URL+"/v1/sandboxes", []byte(`{"image":"python:3.12-slim-bookworm"}`))
	if code != http.StatusBadRequest || !strings.Contains(string(out), "DigestRequired") {
		t.Fatalf("a tag on Substrate: %d %s", code, out)
	}
	code, out = do(t, http.MethodPost, srv.URL+"/v1/sandboxes", []byte(`{"image":"`+pinnedTask+`","env":{"TASK":"one"},"ttlSeconds":120}`))
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, out)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(out, &created)

	actorName := NativeActorName(created.ID, 2*time.Minute)
	a, ok := api.actors[actorName]
	if !ok {
		t.Fatalf("no actor %s among %v", actorName, api.actors)
	}
	tmpl := api.templates[a.GetActorTemplate().GetName()]
	if svc, _ := TemplateService(tmpl.GetMetadata().GetName()); svc != "h" {
		t.Errorf("the per-image template %s is not the service's", tmpl.GetMetadata().GetName())
	}
	c := tmpl.GetContainers()[0]
	env := map[string]string{}
	for _, e := range c.GetEnv() {
		env[e.GetName()] = e.GetValue()
	}
	if c.GetImage() != pinnedTask || env["TASK"] != "one" || env["SANDBOX_EXEC_RUN_AS"] != "65532" || env["SANDBOX_EXEC_TOKEN"] != "t0k" {
		t.Errorf("template container: image %s env %v", c.GetImage(), env)
	}
	if caps := c.GetSecurityContext().GetCapabilities().GetAdd(); !slices.Equal(caps, []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "SETGID", "SETUID"}) {
		t.Errorf("a NonRoot actor's capabilities = %v, want CHOWN, DAC_OVERRIDE, FOWNER, SETGID, SETUID: to hand over the workspace, "+
			"write uploads into it and drop to the sandbox user", caps)
	}
	if lim := tmpl.GetResources().GetLimits(); lim.GetCpuMillicores() != 2000 || lim.GetMemoryBytes() != 3<<30 {
		t.Errorf("template limits = %v", lim)
	}
	if rules := api.egress[actorName]; len(rules) != 3 || rules[2].GetHttp().GetHostnames()[0] != "gw.sys.svc.cluster.local" {
		t.Errorf("egress = %v", rules)
	}
	if s.Actors.ttlOf(actorName) != 2*time.Minute || s.Actors.ttlOf("sbx-x") != 10*time.Minute {
		t.Errorf("TTLs: %v %v", s.Actors.ttlOf(actorName), s.Actors.ttlOf("sbx-x"))
	}

	code, out = do(t, http.MethodPost, srv.URL+"/v1/sandboxes/"+created.ID+"/exec", []byte(`{"command":"echo hi"}`))
	if code != http.StatusOK || exec.calls[len(exec.calls)-1].addr != "ns/"+actorName {
		t.Fatalf("exec: %d %s, calls %v", code, out, exec.calls)
	}
	code, out = do(t, http.MethodGet, srv.URL+"/v1/sandboxes/"+created.ID+"/files?path=logs/reward.txt", nil)
	if code != http.StatusOK || string(out) != "1" {
		t.Fatalf("download: %d %s", code, out)
	}
	code, out = do(t, http.MethodGet, srv.URL+"/v1/sandboxes/"+created.ID, nil)
	if code != http.StatusOK || !strings.Contains(string(out), pinnedTask) || !strings.Contains(string(out), `"ready":true`) {
		t.Fatalf("get: %d %s", code, out)
	}
	if code, _ = do(t, http.MethodDelete, srv.URL+"/v1/sandboxes/"+created.ID, nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d", code)
	}
	if _, ok := api.actors[actorName]; ok {
		t.Error("the actor is still there after DELETE")
	}
	if code, _ = do(t, http.MethodPost, srv.URL+"/v1/sandboxes/"+created.ID+"/exec", []byte(`{"command":"echo hi"}`)); code != http.StatusNotFound {
		t.Errorf("exec after delete: %d", code)
	}
}

// Substrate refusing a sandbox's egress fails the create at once, and the actor goes: the call
// marked it in use, which Delete would otherwise wait on forever.
func TestNativeEgressRefusedFailsFast(t *testing.T) {
	api := &fakeNativeControl{fakeControl: &fakeControl{actors: map[string]*ateapipb.Actor{}},
		templates: map[string]*ateapipb.ActorTemplate{}, egress: map[string][]*ateapipb.EgressRule{}}
	cfg := NativeActorsConfig{ExecImage: "exec@sha256:bb", WorkerPool: "pool", CPU: "1", Memory: "1Gi", Internet: true}
	native, err := cfg.Actors("ns", "h", "t0k")
	if err != nil {
		t.Fatal(err)
	}
	// A rule set Substrate refuses: two "*" rules on all ports.
	all := &ateapipb.Ports{All: &ateapipb.AllPorts{}}
	native.Egress = []*ateapipb.EgressRule{{Http: &ateapipb.HttpRule{Hostnames: []string{"*"}, Ports: all}},
		{TlsPassthrough: &ateapipb.TlsPassthroughRule{Hostnames: []string{"*"}, Ports: all}}}
	a := &ActorSandboxes{API: api, Atespace: "ns", Service: "h", MaxSandboxes: 2, IdleTTL: time.Minute,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Native: native}
	done := make(chan error, 1)
	go func() {
		done <- a.CreateNative(context.Background(), "00000000-0000-4000-8000-000000000001", pinnedTask, nil, time.Minute)
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "refused the sandbox's egress policy") {
			t.Errorf("err = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("CreateNative hung after Substrate refused the egress policy")
	}
	if len(api.actors) != 0 {
		t.Errorf("the actor without its egress was kept: %v", api.actors)
	}
}

func TestNativeEgressRulesAdmitted(t *testing.T) {
	for _, gw := range []string{"", "gw.sys.svc.cluster.local"} {
		if err := egressTie(NativeEgress(true, gw)); err != nil {
			t.Errorf("gateway %q: %v", gw, err)
		}
	}
}
