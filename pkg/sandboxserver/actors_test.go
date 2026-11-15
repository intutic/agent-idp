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
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/intutic/agent-idp/pkg/substrate"
	"github.com/intutic/agent-idp/pkg/substrate/ateapipb"
)

// fakeControl is an in-memory ate-api holding actors; methods a test does not use panic.
type fakeControl struct {
	ateapipb.ControlClient
	mu        sync.Mutex
	actors    map[string]*ateapipb.Actor
	suspended []string
	deleted   []string
}

func (f *fakeControl) GetActor(_ context.Context, in *ateapipb.GetActorRequest, _ ...grpc.CallOption) (*ateapipb.Actor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a, ok := f.actors[in.GetActor().GetName()]; ok {
		return a, nil
	}
	return nil, status.Error(codes.NotFound, "no actor")
}

func (f *fakeControl) CreateActor(_ context.Context, in *ateapipb.CreateActorRequest, _ ...grpc.CallOption) (*ateapipb.Actor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := in.GetActor()
	if _, ok := f.actors[a.GetMetadata().GetName()]; ok {
		return nil, status.Error(codes.AlreadyExists, "exists")
	}
	a.Status = &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED}
	f.actors[a.GetMetadata().GetName()] = a
	return a, nil
}

func (f *fakeControl) ListActors(_ context.Context, _ *ateapipb.ListActorsRequest, _ ...grpc.CallOption) (*ateapipb.ListActorsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &ateapipb.ListActorsResponse{}
	for _, a := range f.actors {
		out.Actors = append(out.Actors, a)
	}
	return out, nil
}

func (f *fakeControl) SuspendActor(_ context.Context, in *ateapipb.SuspendActorRequest, _ ...grpc.CallOption) (*ateapipb.SuspendActorResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.suspended = append(f.suspended, in.GetActor().GetName())
	return &ateapipb.SuspendActorResponse{}, nil
}

func (f *fakeControl) DeleteActor(_ context.Context, in *ateapipb.DeleteActorRequest, _ ...grpc.CallOption) (*ateapipb.Actor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, in.GetActor().GetName())
	delete(f.actors, in.GetActor().GetName())
	return &ateapipb.Actor{}, nil
}

func actor(name, template string, state ateapipb.ActorState, updated time.Time) *ateapipb.Actor {
	return &ateapipb.Actor{
		Metadata:      &ateapipb.ResourceMetadata{Atespace: "ns", Name: name, UpdateTime: timestamppb.New(updated)},
		ActorTemplate: &ateapipb.ObjectRef{Atespace: "ns", Name: template},
		Status:        &ateapipb.ActorStatus{State: state},
	}
}

func TestTemplateService(t *testing.T) {
	for name, want := range map[string]string{"sbxt-tf-0123456789": "tf", "sbxt-a-b-0123456789": "a-b"} {
		if got, ok := TemplateService(name); !ok || got != want {
			t.Errorf("TemplateService(%q) = %q, %v; want %q", name, got, ok, want)
		}
	}
	for _, name := range []string{"kagent-x", "sbxt-", "sbxt-nohash"} {
		if got, ok := TemplateService(name); ok {
			t.Errorf("TemplateService(%q) = %q; want no service", name, got)
		}
	}
}

func TestBuildActorTemplate(t *testing.T) {
	in := ActorTemplateInputs{Namespace: "ns", Service: "tf", Image: "img@sha256:aa", ExecImage: "exec@sha256:bb", Token: "t1", WorkerPool: "pool-c"}
	a := BuildActorTemplate(in)
	if svc, ok := TemplateService(a.GetMetadata().GetName()); !ok || svc != "tf" || a.GetMetadata().GetAtespace() != "ns" {
		t.Fatalf("metadata = %v", a.GetMetadata())
	}
	got := a.GetWorkerSelector().GetMatchLabels()
	if got[substrate.KagentWorkerPoolNameLabel] != "pool-c" || got[substrate.KagentWorkerPoolNamespaceLabel] != "ns" {
		t.Errorf("worker selector = %v", got)
	}
	c := a.GetContainers()[0]
	env := map[string]string{}
	for _, e := range c.GetEnv() {
		env[e.GetName()] = e.GetValue()
	}
	if env["SANDBOX_EXEC_TOKEN"] != "t1" || env["SANDBOX_EXEC_PORT"] != "80" || c.GetImage() != in.Image || c.GetCommand()[0] != "/agentidp-bin/sandbox-exec" {
		t.Errorf("container = %v", c)
	}
	if a.GetVolumes()[0].GetImage().GetReference() != in.ExecImage || a.GetVolumes()[1].GetDurableDir() == nil {
		t.Errorf("volumes = %v", a.GetVolumes())
	}
	if l := a.GetResources().GetLimits(); l.GetCpuMillicores() != 1000 || l.GetMemoryBytes() != 1<<30 {
		t.Errorf("default limits = %v", l)
	}
	if again := BuildActorTemplate(in); again.GetMetadata().GetName() != a.GetMetadata().GetName() {
		t.Error("the same inputs named a different template")
	}
	in.Token = "t2"
	if other := BuildActorTemplate(in); other.GetMetadata().GetName() == a.GetMetadata().GetName() {
		t.Error("a new token kept the template's name: templates are immutable")
	}
	in.Resources = corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")},
		Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")}}
	if l := BuildActorTemplate(in).GetResources().GetLimits(); l.GetCpuMillicores() != 250 || l.GetMemoryBytes() != 512<<20 {
		t.Errorf("limits from the spec = %v", l)
	}

	// A class's snapshot location rides on the template and is part of its name; without one the
	// name is what it was before the field existed.
	noLoc := BuildActorTemplate(in)
	if noLoc.GetSnapshotConfig().GetStorageLocation() != "" {
		t.Errorf("an unset location set %q", noLoc.GetSnapshotConfig().GetStorageLocation())
	}
	in.SnapshotLocation = "s3://snaps/class-a"
	withLoc := BuildActorTemplate(in)
	if withLoc.GetSnapshotConfig().GetStorageLocation() != "s3://snaps/class-a" {
		t.Errorf("storage location = %q", withLoc.GetSnapshotConfig().GetStorageLocation())
	}
	if withLoc.GetMetadata().GetName() == noLoc.GetMetadata().GetName() {
		t.Error("a location kept the template's name: Substrate would keep the old template")
	}
}

func newActors(f *fakeControl, now *time.Time) *ActorSandboxes {
	return &ActorSandboxes{API: f, Atespace: "ns", Service: "tf", Template: "sbxt-tf-0123456789", Tenant: "acme",
		MaxSandboxes: 2, IdleTTL: 30 * time.Minute, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Clock: func() time.Time { return *now }}
}

func TestActorSandboxesAcquire(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &fakeControl{actors: map[string]*ateapipb.Actor{
		"theirs": actor("theirs", "sbxt-other-0123456789", ateapipb.ActorState_ACTOR_STATE_RUNNING, now)}}
	a := newActors(f, &now)
	target, err := a.Acquire(context.Background(), "sbx-1", "acme.1")
	if err != nil || target != "ns/sbx-1" {
		t.Fatalf("Acquire = %q, %v", target, err)
	}
	a.Release("sbx-1")
	if got := f.actors["sbx-1"].GetActorTemplate().GetName(); got != a.Template {
		t.Errorf("created from %q", got)
	}
	if target, err := a.Acquire(context.Background(), "sbx-1", "acme.1"); err != nil || target != "ns/sbx-1" {
		t.Fatalf("Acquire of an existing actor = %q, %v", target, err)
	}
	a.Release("sbx-1")
	var refused *httpError
	if _, err := a.Acquire(context.Background(), "theirs", "acme.x"); !errors.As(err, &refused) || refused.status != http.StatusForbidden {
		t.Errorf("another service's actor: %v", err)
	}
	if _, err := a.Acquire(context.Background(), "sbx-2", "acme.2"); err != nil {
		t.Fatal(err)
	}
	a.Release("sbx-2")
	if _, err := a.Acquire(context.Background(), "sbx-3", "acme.3"); !errors.As(err, &refused) || refused.status != http.StatusTooManyRequests {
		t.Errorf("past maxSandboxes: %v", err)
	}
}

func TestActorSandboxesReap(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &fakeControl{actors: map[string]*ateapipb.Actor{}}
	a := newActors(f, &now)
	tmpl := a.Template
	running := ateapipb.ActorState_ACTOR_STATE_RUNNING
	f.actors["idle"] = actor("idle", tmpl, running, now)
	f.actors["busy"] = actor("busy", tmpl, running, now)
	f.actors["old"] = actor("old", tmpl, ateapipb.ActorState_ACTOR_STATE_SUSPENDED, now.Add(-time.Hour))
	f.actors["theirs"] = actor("theirs", "sbxt-other-0123456789", running, now.Add(-time.Hour))
	if _, err := a.Acquire(context.Background(), "idle", "acme.i"); err != nil {
		t.Fatal(err)
	}
	a.Release("idle")
	if _, err := a.Acquire(context.Background(), "busy", "acme.b"); err != nil {
		t.Fatal(err)
	}
	// A running actor is not suspended before 5 minutes idle. One this process has not seen (as
	// after a restart) counts as used when first seen, however long ago it last changed.
	now = now.Add(4 * time.Minute)
	if err := a.Reap(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.suspended) != 0 || len(f.deleted) != 0 {
		t.Fatalf("after 4m: suspended %v, deleted %v", f.suspended, f.deleted)
	}
	now = now.Add(2 * time.Minute)
	if err := a.Reap(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.suspended) != 1 || f.suspended[0] != "idle" {
		t.Fatalf("after 6m: suspended %v (busy and other services' actors stay)", f.suspended)
	}
	a.Release("busy")
	now = now.Add(31 * time.Minute)
	if err := a.Reap(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.actors["theirs"]; !ok || len(f.actors) != 1 {
		t.Fatalf("after the TTL: actors left %v", f.actors)
	}
}

func TestActorSandboxesAcquireWaitsForAReap(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &fakeControl{actors: map[string]*ateapipb.Actor{}}
	a := newActors(f, &now)
	a.init()
	a.reaping["sbx-1"] = true
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := a.Acquire(ctx, "sbx-1", "acme.1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Acquire during a reap = %v, want it to wait", err)
	}
	f.actors["sbx-2"] = actor("sbx-2", a.Template, ateapipb.ActorState_ACTOR_STATE_DELETING, now)
	var refused *httpError
	if _, err := a.Acquire(context.Background(), "sbx-2", "acme.2"); !errors.As(err, &refused) || refused.status != http.StatusServiceUnavailable {
		t.Fatalf("Acquire of a deleting actor = %v", err)
	}
}
