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

package instance

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/intutic/agent-idp/pkg/kagent/sessionpb"
)

// fakeService is the slice of kagent's SessionService the broker touches: idempotent on
// request_id, FailedPrecondition until the Agent is "ready", NotFound after delete, and it
// records the principal and the Agent reference it saw.
type fakeService struct {
	sessionpb.UnimplementedSessionServiceServer
	mu         sync.Mutex
	ready      bool
	byRequest  map[string]*sessionpb.Session
	principals []string
	agents     []string
}

func (f *fakeService) principal(ctx context.Context) {
	md, _ := metadata.FromIncomingContext(ctx)
	f.principals = append(f.principals, md.Get(PrincipalHeader)...)
}

func (f *fakeService) CreateSession(ctx context.Context, req *sessionpb.CreateSessionRequest) (*sessionpb.CreateSessionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.principal(ctx)
	f.agents = append(f.agents, req.GetAgent().GetNamespace()+"/"+req.GetAgent().GetName())
	if !f.ready {
		return nil, status.Error(codes.FailedPrecondition, "the agent has no successful revision")
	}
	if in, ok := f.byRequest[req.GetRequestId()]; ok {
		return &sessionpb.CreateSessionResponse{Session: in}, nil
	}
	in := &sessionpb.Session{Id: "sess-" + req.GetRequestId(), ContextId: "sess-" + req.GetRequestId(),
		State: sessionpb.RuntimeState_RUNTIME_STATE_CREATING, Agent: &sessionpb.AgentProvenance{Ref: req.GetAgent()}}
	f.byRequest[req.GetRequestId()] = in
	return &sessionpb.CreateSessionResponse{Session: in}, nil
}

func (f *fakeService) GetSession(ctx context.Context, req *sessionpb.GetSessionRequest) (*sessionpb.GetSessionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.principal(ctx)
	for _, in := range f.byRequest {
		if in.GetId() == req.GetSessionId() {
			in.State = sessionpb.RuntimeState_RUNTIME_STATE_READY
			return &sessionpb.GetSessionResponse{Session: in}, nil
		}
	}
	return nil, status.Error(codes.NotFound, "no such session")
}

func (f *fakeService) DeleteSession(ctx context.Context, req *sessionpb.DeleteSessionRequest) (*sessionpb.DeleteSessionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.principal(ctx)
	for k, in := range f.byRequest {
		if in.GetId() == req.GetSessionId() {
			delete(f.byRequest, k)
			return &sessionpb.DeleteSessionResponse{}, nil
		}
	}
	return nil, status.Error(codes.NotFound, "no such session")
}

func startFake(t *testing.T) (*fakeService, string) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	svc := &fakeService{byRequest: map[string]*sessionpb.Session{}}
	srv := grpc.NewServer()
	sessionpb.RegisterSessionServiceServer(srv, svc)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return svc, lis.Addr().String()
}

func TestGRPCBroker_Lifecycle(t *testing.T) {
	svc, addr := startFake(t)
	b := &GRPCBroker{Endpoint: "grpc://" + addr, Principal: "tester"}
	t.Cleanup(func() { _ = b.Close() })
	ctx := context.Background()

	_, err := b.Create(ctx, "team-a", "planner", "req-1")
	if !errors.Is(err, ErrNotReady) {
		t.Fatalf("Create before the agent is ready = %v, want ErrNotReady", err)
	}

	svc.ready = true
	in, err := b.Create(ctx, "team-a", "planner", "req-1")
	if err != nil || in.ID != "sess-req-1" || in.State != StateCreating || in.ContextID != "sess-req-1" {
		t.Fatalf("Create = %+v, %v", in, err)
	}
	if svc.agents[len(svc.agents)-1] != "team-a/planner" {
		t.Fatalf("CreateSession named agent %q, want team-a/planner", svc.agents[len(svc.agents)-1])
	}
	again, err := b.Create(ctx, "team-a", "planner", "req-1")
	if err != nil || again.ID != in.ID {
		t.Fatalf("Create is idempotent on request_id: got %+v, %v", again, err)
	}

	got, err := b.Get(ctx, in.ID)
	if err != nil || got.State != StateReady {
		t.Fatalf("Get = %+v, %v; want Ready", got, err)
	}
	if err := b.Delete(ctx, in.ID); err != nil {
		t.Fatal(err)
	}
	if err := b.Delete(ctx, in.ID); err != nil {
		t.Fatalf("Delete of a gone session must be a no-op, got %v", err)
	}
	gone, err := b.Get(ctx, in.ID)
	if err != nil || gone.State != StateGone {
		t.Fatalf("Get after delete = %+v, %v; want Gone", gone, err)
	}
	for _, p := range svc.principals {
		if p != "tester" {
			t.Fatalf("every call must carry x-user-id=tester, saw %q", p)
		}
	}
	if len(svc.principals) == 0 {
		t.Fatal("no principal recorded")
	}
}

func TestTargetStripsScheme(t *testing.T) {
	for in, want := range map[string]string{"grpc://host:8083": "host:8083", "dns:///api.ate-system.svc:443": "api.ate-system.svc:443", "host:1": "host:1"} {
		if got := Target(in); got != want {
			t.Errorf("Target(%q) = %q, want %q", in, got, want)
		}
	}
}
