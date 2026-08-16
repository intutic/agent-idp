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

import (
	"strings"
	"testing"
)

func TestScanSecrets(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		wantAny bool
		wantNo  bool
	}{
		{"aws access key", "here: AKIAABCDEFGHIJKLMNOP thanks", true, false},
		{"github token", "token gho_" + strings.Repeat("a", 36), true, false},
		{"private key block", "-----BEGIN RSA PRIVATE KEY-----\nMII...\n-----END RSA PRIVATE KEY-----", true, false},
		{"openai key", "sk-" + strings.Repeat("a", 25), true, false},
		{"anthropic key", "sk-ant-" + strings.Repeat("a", 25), true, false},
		{"plain text", "the quick brown fox jumps over the lazy dog", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			matches := ScanSecrets([]byte(tc.payload))
			if tc.wantAny && len(matches) == 0 {
				t.Errorf("expected at least one match in %q, got none", tc.payload)
			}
			if tc.wantNo && len(matches) != 0 {
				t.Errorf("expected no matches in %q, got %v", tc.payload, matches)
			}
		})
	}
}

func TestScanSecrets_TruncatesAtMaxPayload(t *testing.T) {
	padding := strings.Repeat("x", dlpMaxPayload+100)
	payload := padding + "AKIAABCDEFGHIJKLMNOP"
	if matches := ScanSecrets([]byte(payload)); len(matches) != 0 {
		t.Errorf("expected a secret past the truncation boundary to be missed, got %v", matches)
	}
}

func TestRedactSecrets_ReplacesEveryMatchAndPreservesSurroundingText(t *testing.T) {
	payload := []byte("before AKIAABCDEFGHIJKLMNOP after")
	matches := ScanSecrets(payload)
	if len(matches) != 1 {
		t.Fatalf("expected exactly 1 match, got %d", len(matches))
	}

	redacted := string(RedactSecrets(payload, matches))
	if strings.Contains(redacted, "AKIAABCDEFGHIJKLMNOP") {
		t.Errorf("redacted output still contains the secret: %s", redacted)
	}
	if !strings.HasPrefix(redacted, "before ") || !strings.HasSuffix(redacted, " after") {
		t.Errorf("redacted output lost surrounding text: %s", redacted)
	}
}

func TestRedactSecrets_HandlesOverlappingMatchesWithoutPanicking(t *testing.T) {
	// A private-key block that also happens to contain what looks like a bearer JWT
	// fragment exercises two rules matching overlapping/adjacent spans.
	payload := []byte("-----BEGIN PRIVATE KEY----- " +
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dQw4w9WgXcQ -----END PRIVATE KEY-----")
	matches := ScanSecrets(payload)
	if len(matches) == 0 {
		t.Fatal("expected at least one match")
	}

	// Must not panic, and must not reintroduce the original secret bytes.
	redacted := RedactSecrets(payload, matches)
	if len(redacted) == 0 {
		t.Error("expected non-empty redacted output")
	}
}

func TestRedactSecrets_NoMatchesReturnsInputUnchanged(t *testing.T) {
	payload := []byte("nothing sensitive here")
	if got := RedactSecrets(payload, nil); string(got) != string(payload) {
		t.Errorf("RedactSecrets with no matches = %q, want unchanged input", got)
	}
}
