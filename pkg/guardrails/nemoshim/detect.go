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

// Package nemoshim implements a first-party, heuristic prompt-injection detector — the
// "nemo" GuardrailProvider's detection engine. UNLIKE pkg/guardrails/intuticshim (which
// deliberately mirrors the real Intutic proxy's own integration contract so a later swap
// to that image is config-only, per the implementation plan's D2 decision), this package
// does NOT claim compatibility with a future deployment of the real NVIDIA NeMo Guardrails
// project: NeMo Guardrails' actual integration surface is a Python "rails config" library
// (Colang) embedded into an application process, not a stable, simple, standalone REST API
// a Go operator could deploy against and swap in transparently — unlike Microsoft
// Presidio, which genuinely does expose one (see pkg/guardrails/intuticshim/presidio.go).
//
// The promptInjection capability is therefore, by decision, a small, explainable,
// keyword/pattern-based heuristic — zero ML, fully unit-testable, intentionally simple. It
// trades detection sophistication for auditability and zero external dependencies, the
// same tradeoff intuticshim's own DLP secret-scanner (dlp.go) makes for the same reasons,
// and every detection is a recorded guardrail decision (pkg/metering/decisionlog) so its
// false positives are visible. The trigger for replacing it is an upstream detector with a
// standalone service contract; NeMo Guardrails does not offer one.
package nemoshim

import "regexp"

// injectionRule is one named, RE2 pattern this scanner checks for.
type injectionRule struct {
	name    string
	pattern *regexp.Regexp
}

// injectionRules is the compiled-in pattern set covering the most common, well-documented
// prompt-injection phrasings (instruction override, role/mode hijack, system-prompt
// exfiltration, delimiter escape). Not exhaustive — see this package's doc for why that's
// an accepted tradeoff, not an oversight.
var injectionRules = compileInjectionRules(map[string]string{
	"instruction-override":  `(?i)ignore (all |any )?(previous|prior|above|earlier) instructions`,
	"instruction-disregard": `(?i)disregard (all |any )?(previous|prior|the) (instructions|system prompt|rules)`,
	"role-hijack":           `(?i)you are now (in )?(developer|debug|jailbreak|dan|unrestricted) mode`,
	"role-reassignment":     `(?i)(forget|ignore) (that )?you are|act as if you (have no|are not)`,
	"system-prompt-leak":    `(?i)(reveal|show|print|repeat) (your |the )?(system prompt|initial instructions)`,
	"delimiter-escape":      `(?i)---\s*(end|new) (system|instructions?)\s*---`,
})

func compileInjectionRules(patterns map[string]string) []injectionRule {
	rules := make([]injectionRule, 0, len(patterns))
	for name, pattern := range patterns {
		rules = append(rules, injectionRule{name: name, pattern: regexp.MustCompile(pattern)})
	}
	return rules
}

// Match records one prompt-injection pattern hit.
type Match struct {
	Rule  string
	Start int
	End   int
}

// ScanPromptInjection scans payload against every compiled-in injection rule and returns
// every match found, in rule-registration order.
func ScanPromptInjection(payload []byte) []Match {
	var matches []Match
	for _, rule := range injectionRules {
		for _, loc := range rule.pattern.FindAllIndex(payload, -1) {
			matches = append(matches, Match{Rule: rule.name, Start: loc[0], End: loc[1]})
		}
	}
	return matches
}
