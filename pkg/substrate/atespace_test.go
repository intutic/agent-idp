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
	"testing"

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
