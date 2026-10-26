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

package harness

import (
	"slices"
	"testing"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

func TestClassNameAndUsesClass(t *testing.T) {
	if got := ClassName("LangGraph"); got != "langgraph" {
		t.Errorf("ClassName(LangGraph) = %q", got)
	}
	for typ, want := range map[string]bool{"LangGraph": true, "my-harness": true, "Custom": false, "Declarative": false, "": false} {
		if got := UsesClass(typ); got != want {
			t.Errorf("UsesClass(%q) = %v, want %v", typ, got, want)
		}
	}
}

func TestResolvePortAndBridge(t *testing.T) {
	if c := Resolve(platformv1beta1.HarnessSpec{Type: "Custom", Image: "mine:1"}, nil); c.Port != Port || c.Bridge != nil {
		t.Errorf("Custom serves the contract's port, with no bridge: %+v", c)
	}
	plain := &platformv1beta1.HarnessClass{Spec: platformv1beta1.HarnessClassSpec{Image: platformv1beta1.HarnessClassImage{Repository: "h", Tag: "1"}}}
	if c := Resolve(platformv1beta1.HarnessSpec{Type: "X"}, plain); c.Port != Port || c.Bridge != nil {
		t.Errorf("a class without a2aPort serves the contract's port: %+v", c)
	}
	bridged := &platformv1beta1.HarnessClass{Spec: platformv1beta1.HarnessClassSpec{
		Image:   platformv1beta1.HarnessClassImage{Repository: "user/agentcore", Tag: "1"},
		A2APort: 8081,
		Bridge: &platformv1beta1.HarnessClassBridge{
			Image: platformv1beta1.HarnessClassImage{Repository: "ghcr.io/x/bridge", Tag: "1"},
			Args:  []string{"--upstream", "http://127.0.0.1:8080"},
		},
	}}
	c := Resolve(platformv1beta1.HarnessSpec{Type: "X"}, bridged)
	if c.Port != 8081 || c.Bridge == nil || c.Bridge.Image != "ghcr.io/x/bridge:1" || c.Bridge.Port != 8081 ||
		!slices.Equal(c.Bridge.Args, []string{"--upstream", "http://127.0.0.1:8080"}) {
		t.Errorf("a bridged class serves its a2aPort through its bridge: %+v (bridge %+v)", c, c.Bridge)
	}
	if A2APort(nil) != Port || A2APort(bridged) != 8081 {
		t.Error("A2APort is the class's a2aPort, or the contract's")
	}
}

func TestResolve(t *testing.T) {
	custom := platformv1beta1.HarnessSpec{Type: "Custom", Image: "mine:1", Command: []string{"/run"},
		Env: []platformv1beta1.HarnessEnvVar{{Name: "A", Value: "1"}}}
	c := Resolve(custom, nil)
	if c.Image != "mine:1" || !slices.Equal(c.Command, []string{"/run"}) || len(c.Env) != 1 {
		t.Errorf("Custom resolves to its own spec, got %+v", c)
	}

	class := &platformv1beta1.HarnessClass{Spec: platformv1beta1.HarnessClassSpec{
		Image: platformv1beta1.HarnessClassImage{Repository: "ghcr.io/x/h", Digest: "sha256:abc"},
		Defaults: platformv1beta1.HarnessClassDefaults{
			Command: []string{"python", "main.py"}, Args: []string{"--quiet"},
			Env: []platformv1beta1.HarnessEnvVar{{Name: "LOG_LEVEL", Value: "info"}, {Name: "MODE", Value: "chat"}},
		},
	}}
	c = Resolve(platformv1beta1.HarnessSpec{Type: "X"}, class)
	if c.Image != "ghcr.io/x/h@sha256:abc" {
		t.Errorf("image = %q, want the digest-pinned reference", c.Image)
	}
	if !slices.Equal(c.Command, []string{"python", "main.py"}) || !slices.Equal(c.Args, []string{"--quiet"}) {
		t.Errorf("class defaults not applied: %+v", c)
	}

	c = Resolve(platformv1beta1.HarnessSpec{Type: "X", Args: []string{"--verbose"},
		Env: []platformv1beta1.HarnessEnvVar{{Name: "LOG_LEVEL", Value: "debug"}, {Name: "EXTRA", Value: "1"}}}, class)
	if !slices.Equal(c.Command, []string{"python", "main.py"}) || !slices.Equal(c.Args, []string{"--verbose"}) {
		t.Errorf("the agent's args replace the class's and its command stands: %+v", c)
	}
	got := map[string]string{}
	for _, e := range c.Env {
		if _, dup := got[e.Name]; dup {
			t.Errorf("%s appears twice", e.Name)
		}
		got[e.Name] = e.Value
	}
	if got["LOG_LEVEL"] != "debug" || got["MODE"] != "chat" || got["EXTRA"] != "1" {
		t.Errorf("env = %v, want the class's merged under the agent's by name", got)
	}
}
