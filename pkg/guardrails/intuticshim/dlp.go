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

package intuticshim

import "regexp"

// dlpMaxPayload bounds how much of a request/response body DLP scans — the implementation
// plan's 256KiB cap. Go's regexp package compiles to RE2 (linear-time, no catastrophic
// backtracking), so this cap is a cost/latency bound, not a safety requirement; scanning an
// unbounded streamed body would still blow the <25ms p95 budget on a large payload.
const dlpMaxPayload = 256 * 1024

// secretRule is one named, RE2 pattern this scanner checks for.
type secretRule struct {
	name    string
	pattern *regexp.Regexp
}

// secretRules is the compiled-in secret-pattern set — high-confidence, low-false-positive
// patterns for credential formats with a recognizable prefix/shape, not a general PII
// detector (that's the presidio provider's job, per GuardrailDLPSpec.PII). Every pattern is
// compiled once at package init, not per-request.
var secretRules = compileSecretRules(map[string]string{
	"aws-access-key-id":  `AKIA[0-9A-Z]{16}`,
	"aws-secret-key":     `(?i)aws_secret_access_key\s*[:=]\s*['"]?[A-Za-z0-9/+=]{40}['"]?`,
	"github-token":       `gh[pousr]_[A-Za-z0-9]{36,255}`,
	"gitlab-token":       `glpat-[A-Za-z0-9_-]{20,}`,
	"slack-token":        `xox[baprs]-[0-9A-Za-z-]{10,}`,
	"private-key-block":  `-----BEGIN (RSA |EC |OPENSSH |DSA |PGP )?PRIVATE KEY-----`,
	"openai-api-key":     `sk-[A-Za-z0-9]{20,}`,
	"anthropic-api-key":  `sk-ant-[A-Za-z0-9_-]{20,}`,
	"generic-bearer-jwt": `eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`,
	"stripe-key":         `(sk|rk)_(live|test)_[A-Za-z0-9]{16,}`,
})

func compileSecretRules(patterns map[string]string) []secretRule {
	rules := make([]secretRule, 0, len(patterns))
	for name, pattern := range patterns {
		rules = append(rules, secretRule{name: name, pattern: regexp.MustCompile(pattern)})
	}
	return rules
}

// DLPMatch records one secret-pattern hit.
type DLPMatch struct {
	Rule  string
	Start int
	End   int
}

// ScanSecrets scans payload (truncated to dlpMaxPayload) against every compiled-in secret
// rule and returns every match found, in rule-registration order. Callers on the redact
// path use the offsets to replace matched spans; callers on the block path only need
// len(matches) > 0.
func ScanSecrets(payload []byte) []DLPMatch {
	if len(payload) > dlpMaxPayload {
		payload = payload[:dlpMaxPayload]
	}

	var matches []DLPMatch
	for _, rule := range secretRules {
		for _, loc := range rule.pattern.FindAllIndex(payload, -1) {
			matches = append(matches, DLPMatch{Rule: rule.name, Start: loc[0], End: loc[1]})
		}
	}
	return matches
}

// RedactSecrets returns a copy of payload with every matched span replaced by a fixed
// placeholder naming the rule that matched (e.g. "[REDACTED:aws-access-key-id]") — the
// placeholder is deliberately not the same length as the original, since preserving secret
// length is itself a minor information leak and nothing downstream depends on byte-exact
// offsets surviving redaction.
func RedactSecrets(payload []byte, matches []DLPMatch) []byte {
	if len(matches) == 0 {
		return payload
	}

	sorted := make([]DLPMatch, len(matches))
	copy(sorted, matches)
	sortMatchesByStart(sorted)

	out := make([]byte, 0, len(payload))
	cursor := 0
	for _, m := range sorted {
		if m.Start < cursor {
			continue // overlapping match against an already-redacted span; skip it
		}
		out = append(out, payload[cursor:m.Start]...)
		out = append(out, []byte("[REDACTED:"+m.Rule+"]")...)
		cursor = m.End
	}
	out = append(out, payload[cursor:]...)
	return out
}

// sortMatchesByStart is a tiny insertion sort — the match count per request is always
// small (a handful at most), so this avoids pulling in sort.Slice's reflection overhead on
// the hot proxy path.
func sortMatchesByStart(matches []DLPMatch) {
	for i := 1; i < len(matches); i++ {
		for j := i; j > 0 && matches[j-1].Start > matches[j].Start; j-- {
			matches[j-1], matches[j] = matches[j], matches[j-1]
		}
	}
}
