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
	"testing"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

func TestCatalog(t *testing.T) {
	c, err := ParseCatalog(`{"LangGraph":"ghcr.io/intutic/harness-langgraph:dev","OpenHands":"ghcr.io/intutic/harness-openhands@sha256:abc","Aider":""}`)
	if err != nil {
		t.Fatal(err)
	}
	if img, ok := c.Image(platformv1beta1.HarnessSpec{Type: "LangGraph"}); !ok || img != "ghcr.io/intutic/harness-langgraph:dev" {
		t.Errorf("catalog type resolves to its image: %q %v", img, ok)
	}
	if _, ok := c.Image(platformv1beta1.HarnessSpec{Type: "Aider"}); ok {
		t.Error("an empty entry is no entry")
	}
	if _, ok := c.Image(platformv1beta1.HarnessSpec{Type: "Goose"}); ok {
		t.Error("a type the install has no image for is unresolved")
	}
	if img, ok := c.Image(platformv1beta1.HarnessSpec{Type: "Custom", Image: "me:1"}); !ok || img != "me:1" {
		t.Error("Custom brings its own image")
	}
	if _, ok := c.Image(platformv1beta1.HarnessSpec{Type: "Declarative"}); ok {
		t.Error("Declarative has no image: kagent runs it")
	}
	if !IsCatalogType("CrewAI") || IsCatalogType("Custom") || IsCatalogType("Declarative") {
		t.Error("IsCatalogType")
	}
	if _, err := ParseCatalog(`[1]`); err == nil {
		t.Error("a non-object must be rejected")
	}
	if empty, err := ParseCatalog(""); err != nil || len(empty) != 0 {
		t.Error("empty env → empty catalog")
	}
}
