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

package substrate

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/intutic/agent-idp/pkg/substrate/ateapipb"
)

func TestSetMember(t *testing.T) {
	policy := func(bindings ...*ateapipb.Binding) *ateapipb.AccessPolicy {
		return &ateapipb.AccessPolicy{Bindings: bindings}
	}
	b := func(role string, members ...string) *ateapipb.Binding {
		return &ateapipb.Binding{Role: role, Members: members}
	}
	for _, c := range []struct {
		name    string
		in      *ateapipb.AccessPolicy
		grant   bool
		changed bool
		want    map[string][]string
	}{
		{"grant into an empty policy", policy(), true, true, map[string][]string{"editor": {"user:a"}}},
		{"grant beside another member", policy(b("editor", "user:b"), b("owner", "user:o")), true, true,
			map[string][]string{"editor": {"user:b", "user:a"}, "owner": {"user:o"}}},
		{"grant what is held", policy(b("editor", "user:a")), true, false, map[string][]string{"editor": {"user:a"}}},
		{"revoke keeps the others", policy(b("editor", "user:a", "user:b")), false, true, map[string][]string{"editor": {"user:b"}}},
		{"revoking the last member drops the binding", policy(b("editor", "user:a"), b("owner", "user:o")), false, true,
			map[string][]string{"owner": {"user:o"}}},
		{"revoke what is not held", policy(b("owner", "user:o")), false, false, map[string][]string{"owner": {"user:o"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := setMember(c.in, "editor", "user:a", c.grant); got != c.changed {
				t.Fatalf("changed = %v, want %v", got, c.changed)
			}
			got := map[string][]string{}
			for _, x := range c.in.GetBindings() {
				got[x.GetRole()] = x.GetMembers()
			}
			if len(got) != len(c.want) {
				t.Fatalf("bindings = %v, want %v", got, c.want)
			}
			for role, members := range c.want {
				if g := got[role]; len(g) != len(members) || (len(g) > 0 && g[len(g)-1] != members[len(members)-1]) {
					t.Fatalf("bindings = %v, want %v", got, c.want)
				}
			}
		})
	}
}

// pruneFake is ate-api for PruneAtespaces: atespaces with their age, contents and policy.
type pruneFake struct {
	ateapipb.ControlClient
	age      map[string]time.Duration
	actors   map[string]int
	policies map[string]bool
	deleted  []string
}

func (f *pruneFake) ListAtespaces(_ context.Context, in *ateapipb.ListAtespacesRequest, _ ...grpc.CallOption) (*ateapipb.ListAtespacesResponse, error) {
	names := slices.Sorted(maps.Keys(f.age))
	page, next := names[:2], "p2" // two pages, so pagination is exercised
	if in.GetOptions().GetPageToken() == "p2" {
		page, next = names[2:], ""
	}
	out := &ateapipb.ListAtespacesResponse{NextPageToken: next}
	for _, n := range page {
		out.Atespaces = append(out.Atespaces, &ateapipb.Atespace{Metadata: &ateapipb.ResourceMetadata{Name: n,
			CreateTime: timestamppb.New(time.Now().Add(-f.age[n]))}})
	}
	return out, nil
}

func (f *pruneFake) ListActors(_ context.Context, in *ateapipb.ListActorsRequest, _ ...grpc.CallOption) (*ateapipb.ListActorsResponse, error) {
	out := &ateapipb.ListActorsResponse{}
	for range f.actors[in.GetAtespace()] {
		out.Actors = append(out.Actors, &ateapipb.Actor{})
	}
	return out, nil
}

func (f *pruneFake) ListActorTemplates(context.Context, *ateapipb.ListActorTemplatesRequest, ...grpc.CallOption) (*ateapipb.ListActorTemplatesResponse, error) {
	return &ateapipb.ListActorTemplatesResponse{}, nil
}

func (f *pruneFake) DeleteAtespaceAccessPolicy(
	_ context.Context, in *ateapipb.DeleteAtespaceAccessPolicyRequest, _ ...grpc.CallOption,
) (*ateapipb.AccessPolicy, error) {
	if in.GetName() != accessPolicyName {
		return nil, status.Error(codes.InvalidArgument, "name")
	}
	if !f.policies[in.GetAtespace().GetName()] {
		return nil, status.Error(codes.NotFound, "no policy")
	}
	delete(f.policies, in.GetAtespace().GetName())
	return &ateapipb.AccessPolicy{}, nil
}

func (f *pruneFake) DeleteAtespace(_ context.Context, in *ateapipb.DeleteAtespaceRequest, _ ...grpc.CallOption) (*ateapipb.Atespace, error) {
	n := in.GetAtespace().GetName()
	if f.actors[n] > 0 || f.policies[n] { // as ate-api: a foreign key holds a non-empty atespace
		return nil, status.Error(codes.FailedPrecondition, "not empty")
	}
	f.deleted = append(f.deleted, n)
	return &ateapipb.Atespace{}, nil
}

func TestPruneAtespaces(t *testing.T) {
	f := &pruneFake{
		age:      map[string]time.Duration{"gone": time.Hour, "gone-with-policy": time.Hour, "live": time.Hour, "orphan-actors": time.Hour, "young": time.Minute},
		actors:   map[string]int{"orphan-actors": 2},
		policies: map[string]bool{"gone-with-policy": true},
	}
	keep := func(n string) bool { return n == "live" }
	pruned, busy, err := PruneAtespaces(context.Background(), f, keep, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"gone", "gone-with-policy"}; !slices.Equal(pruned, want) || !slices.Equal(f.deleted, want) {
		t.Errorf("pruned %v, deleted %v; want %v (a kept, young or non-empty atespace stays)", pruned, f.deleted, want)
	}
	if !slices.Equal(busy, []string{"orphan-actors"}) {
		t.Errorf("busy = %v, want the atespace still holding actors", busy)
	}
}
