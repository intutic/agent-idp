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

package litellm

import "testing"

func TestSessionKeyAlias_RoundTrip(t *testing.T) {
	alias := SessionKeyAlias("team-a", "planner", "planner-session-abc123")
	if alias != "ma-team-a-planner+planner-session-abc123" {
		t.Fatalf("alias = %q", alias)
	}
	agent, session := SplitKeyAlias(alias)
	if agent != "ma-team-a-planner" || session != "planner-session-abc123" {
		t.Errorf("split = %q, %q", agent, session)
	}
	if agent, session := SplitKeyAlias(KeyAlias("team-a", "planner")); agent != "ma-team-a-planner" || session != "" {
		t.Errorf("an agent alias has no session: %q, %q", agent, session)
	}
}
