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
	"encoding/json"
	"fmt"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// Catalog maps the catalog harness types (HarnessSpec.Type's enum minus Declarative and
// Custom: OpenHands, SWEAgent, ClaudeCode, Goose, Aider, LangGraph, CrewAI, AutoGen, GoogleADK,
// MSAgentFramework) to the platform-built image that runs them. The chart owns the mapping
// (values `harnessCatalog`, one entry per type, digest-pinnable) and hands it to the operator
// as the HARNESS_CATALOG env var, a JSON object of type → image reference; the sandbox facet
// resolves an agent's image through it and reports HarnessImageUnresolved for a type the
// install has no image for. Declarative agents have no image (kagent runs them) and Custom
// agents bring their own.
type Catalog map[string]string

// ParseCatalog decodes the HARNESS_CATALOG JSON object; "" is an empty catalog.
func ParseCatalog(raw string) (Catalog, error) {
	if raw == "" {
		return Catalog{}, nil
	}
	var c Catalog
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return nil, fmt.Errorf("HARNESS_CATALOG must be a JSON object of harness type to image: %w", err)
	}
	for t, img := range c {
		if img == "" {
			delete(c, t)
		}
	}
	return c, nil
}

// Image is the container image a harness spec runs as: the spec's own image for Custom, the
// catalog's entry for a catalog type. ok is false when there is nothing to run — a Declarative
// harness (kagent's) or a catalog type this install has no image for.
func (c Catalog) Image(spec platformv1beta1.HarnessSpec) (image string, ok bool) {
	switch spec.Type {
	case platformv1beta1.HarnessTypeCustom:
		return spec.Image, spec.Image != ""
	case platformv1beta1.HarnessTypeDeclarative, "":
		return "", false
	default:
		image, ok = c[spec.Type]
		return image, ok
	}
}

// IsCatalogType reports whether t names a platform-built harness (neither Declarative nor Custom).
func IsCatalogType(t string) bool {
	return t != "" && t != platformv1beta1.HarnessTypeDeclarative && t != platformv1beta1.HarnessTypeCustom
}
