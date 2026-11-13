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
	"slices"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/intutic/agent-idp/pkg/substrate/ateapipb"
)

// accessPolicyName is every access policy's: a scope has one.
const accessPolicyName = "default"

// EnsureAtespace creates the atespace name unless it exists.
func EnsureAtespace(ctx context.Context, api ateapipb.ControlClient, name string) error {
	_, err := api.CreateAtespace(ctx, &ateapipb.CreateAtespaceRequest{Atespace: &ateapipb.Atespace{Metadata: &ateapipb.ResourceMetadata{Name: name}}})
	if status.Code(err) == codes.AlreadyExists {
		return nil
	}
	return err
}

// SetAtespaceMember grants (or, with grant false, revokes) role on atespace to member
// ("user:<principal>"), keeping the policy's other bindings.
func SetAtespaceMember(ctx context.Context, api ateapipb.ControlClient, atespace, role, member string, grant bool) error {
	ref := &ateapipb.ObjectRef{Name: atespace}
	policy, err := api.GetAtespaceAccessPolicy(ctx, &ateapipb.GetAtespaceAccessPolicyRequest{Atespace: ref, Name: accessPolicyName})
	if status.Code(err) == codes.NotFound {
		if !grant {
			return nil
		}
		_, err = api.CreateAtespaceAccessPolicy(ctx, &ateapipb.CreateAtespaceAccessPolicyRequest{Atespace: ref,
			AccessPolicy: &ateapipb.AccessPolicy{Metadata: &ateapipb.ResourceMetadata{Name: accessPolicyName},
				Bindings: []*ateapipb.Binding{{Role: role, Members: []string{member}}}}})
		return err
	}
	if err != nil {
		return err
	}
	if !setMember(policy, role, member, grant) {
		return nil
	}
	_, err = api.UpdateAtespaceAccessPolicy(ctx, &ateapipb.UpdateAtespaceAccessPolicyRequest{Atespace: ref, AccessPolicy: policy})
	return err
}

// setMember edits policy's bindings and answers whether it changed.
func setMember(policy *ateapipb.AccessPolicy, role, member string, grant bool) bool {
	for _, b := range policy.GetBindings() {
		if b.GetRole() != role {
			continue
		}
		has := slices.Contains(b.GetMembers(), member)
		switch {
		case grant && !has:
			b.Members = append(b.Members, member)
			return true
		case !grant && has:
			b.Members = slices.DeleteFunc(b.Members, func(m string) bool { return m == member })
			policy.Bindings = slices.DeleteFunc(policy.Bindings, func(b *ateapipb.Binding) bool { return len(b.GetMembers()) == 0 })
			return true
		}
		return false
	}
	if !grant {
		return false
	}
	policy.Bindings = append(policy.Bindings, &ateapipb.Binding{Role: role, Members: []string{member}})
	return true
}

// PruneAtespaces deletes the atespaces keep refuses that are older than minAge and empty but for
// their access policy, and answers the ones it deleted and the ones it kept because they still hold
// actors or templates. kagent makes an atespace per namespace and never deletes one, so without
// this every namespace that ever ran an agent leaves one behind.
func PruneAtespaces(ctx context.Context, api ateapipb.ControlClient, keep func(string) bool, minAge time.Duration) (pruned, busy []string, err error) {
	var names []string
	for token := ""; ; {
		resp, err := api.ListAtespaces(ctx, &ateapipb.ListAtespacesRequest{Options: &ateapipb.ListOptions{PageToken: token}})
		if err != nil {
			return nil, nil, err
		}
		for _, a := range resp.GetAtespaces() {
			md := a.GetMetadata()
			if created := md.GetCreateTime(); keep(md.GetName()) || (created != nil && time.Since(created.AsTime()) < minAge) {
				continue
			}
			names = append(names, md.GetName())
		}
		if token = resp.GetNextPageToken(); token == "" {
			break
		}
	}
	for _, name := range names {
		empty, err := atespaceEmpty(ctx, api, name)
		if err != nil {
			return pruned, busy, err
		}
		if !empty {
			busy = append(busy, name)
			continue
		}
		ref := &ateapipb.ObjectRef{Name: name}
		_, err = api.DeleteAtespaceAccessPolicy(ctx, &ateapipb.DeleteAtespaceAccessPolicyRequest{Atespace: ref, Name: accessPolicyName})
		if err != nil && status.Code(err) != codes.NotFound {
			return pruned, busy, err
		}
		_, err = api.DeleteAtespace(ctx, &ateapipb.DeleteAtespaceRequest{Atespace: ref})
		switch status.Code(err) {
		case codes.OK, codes.NotFound:
			pruned = append(pruned, name)
		case codes.FailedPrecondition: // something landed in it since the check
			busy = append(busy, name)
		default:
			return pruned, busy, err
		}
	}
	return pruned, busy, nil
}

// atespaceEmpty answers whether atespace holds no actor and no actor template.
func atespaceEmpty(ctx context.Context, api ateapipb.ControlClient, atespace string) (bool, error) {
	one := &ateapipb.ListOptions{PageSize: 1}
	actors, err := api.ListActors(ctx, &ateapipb.ListActorsRequest{Atespace: atespace, Options: one})
	if err != nil {
		return false, err
	}
	templates, err := api.ListActorTemplates(ctx, &ateapipb.ListActorTemplatesRequest{Atespace: atespace, Options: one})
	if err != nil {
		return false, err
	}
	return len(actors.GetActors()) == 0 && len(templates.GetActorTemplates()) == 0, nil
}
