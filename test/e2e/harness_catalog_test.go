//go:build e2e
// +build e2e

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

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/intutic/agent-idp/test/utils"
)

// catalogClass is one HarnessClass of hack/harness-catalog.yaml, the list the chart installs:
// the matrices of M25 (the light tier), M25b (the nightly tier), M30, M31b and M45b (those two
// tiers), and M51 (the vendor tier) read it, so a class added to the catalog joins them.
type catalogClass struct {
	Class string `json:"class"`
	Type  string `json:"type"`
	Image string `json:"image"`
	Tier  string `json:"tier"`
	Tools string `json:"tools"`
	// Capabilities holds the capabilities a matrix reads: the vendors a vendor-tier class runs on.
	Capabilities struct {
		VendorModels []string `json:"vendorModels"`
	} `json:"capabilities"`
}

// harnessCatalog answers the catalog's classes, in its order; tiers narrows them to those tiers.
// E2E_SKIP_HARNESS_CLASSES (comma-separated class names) leaves out classes whose images a cluster
// does not have: Open WebUI's image (several GB) is built and checked in CI and loaded into a
// laptop's kind cluster only when asked.
func harnessCatalog(tiers ...string) []catalogClass {
	skip := skippedHarnessClasses()
	var kept []catalogClass
	for _, c := range harnessCatalogAll(tiers...) {
		if !skip[c.Class] {
			kept = append(kept, c)
		}
	}
	return kept
}

func harnessCatalogAll(tiers ...string) []catalogClass {
	dir, err := utils.GetProjectDir()
	if err != nil {
		panic(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "hack", "harness-catalog.yaml"))
	if err != nil {
		panic(err)
	}
	var cat struct {
		Classes []catalogClass `json:"classes"`
	}
	if err := yaml.Unmarshal(raw, &cat); err != nil {
		panic(fmt.Sprintf("hack/harness-catalog.yaml: %v", err))
	}
	if len(tiers) == 0 {
		return cat.Classes
	}
	var out []catalogClass
	for _, c := range cat.Classes {
		for _, t := range tiers {
			if c.Tier == t {
				out = append(out, c)
			}
		}
	}
	return out
}

// skippedHarnessClasses are the classes E2E_SKIP_HARNESS_CLASSES names (see harnessCatalog).
func skippedHarnessClasses() map[string]bool {
	skip := map[string]bool{}
	for _, name := range strings.Split(os.Getenv("E2E_SKIP_HARNESS_CLASSES"), ",") {
		if name = strings.TrimSpace(name); name != "" {
			skip[name] = true
		}
	}
	return skip
}
