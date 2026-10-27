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
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// intuticProxy is a guardian in front of an upstream answering as the Intutic proxy does, with
// the audit events it records.
func intuticProxy(t *testing.T, intutic bool, answer http.HandlerFunc) (*Proxy, func() []AuditEvent) {
	t.Helper()
	upstream := newUpstream(t, answer)
	p := NewProxy(upstream.URL, testUpstreamKey, Config{Intutic: intutic})
	var mu sync.Mutex
	var events []AuditEvent
	p.AuditFunc = func(e AuditEvent) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, e)
	}
	return p, func() []AuditEvent {
		mu.Lock()
		defer mu.Unlock()
		return append([]AuditEvent(nil), events...)
	}
}

func call(p *Proxy, session string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[]}`))
	req.Header.Set(sessionHeader, session)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	return rec
}

func TestAnInBandIntuticRefusalIsRecordedAsTheGuardiansDecision(t *testing.T) {
	const refusal = `{"choices":[{"message":{"role":"assistant","content":"[Intutic] Blocked tool call: reverse."}}]}`
	p, events := intuticProxy(t, true, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Intutic-Refusal", "TOOL_DENIED")
		w.Header().Set("X-Intutic-Refusal-Rule", "deny_tools.reverse")
		_, _ = io.WriteString(w, refusal)
	})
	rec := call(p, "s1")
	if rec.Code != http.StatusOK || rec.Body.String() != refusal {
		t.Fatalf("the refusal must reach the harness as it is: %d %s", rec.Code, rec.Body.String())
	}
	got := events()
	if len(got) != 1 || got[0].Rule != "intutic.deny_tools.reverse" || got[0].Verdict != "HIJACK" || got[0].Session != "s1" || got[0].Direction != "response" {
		t.Errorf("audit = %+v, want one HIJACK of rule intutic.deny_tools.reverse on session s1", got)
	}
}

func TestAnIntuticRefusalStatusIsRecordedWithItsVerdict(t *testing.T) {
	for _, tc := range []struct {
		status        int
		body, verdict string
		rule          string
	}{
		{403, `{"error":{"message":"Forbidden tool call: echo","type":"policy_denied"}}`, "KILL", "intutic.policy_denied"},
		{409, `{"error":{"message":"revise the approach","type":"policy_reask"}}`, "REASK", "intutic.policy_reask"},
		{403, `{"error":{"message":"paused","type":"loop_run","code":"LOOP_RUN_PENDING_REVIEW"}}`, "HOLD", "intutic.LOOP_RUN_PENDING_REVIEW"},
	} {
		p, events := intuticProxy(t, true, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		})
		if rec := call(p, "s2"); rec.Code != tc.status {
			t.Errorf("status %d reached the harness as %d", tc.status, rec.Code)
		}
		got := events()
		if len(got) != 1 || got[0].Verdict != tc.verdict || got[0].Rule != tc.rule || got[0].Direction != "request" {
			t.Errorf("%s: audit = %+v, want one %s of %s", tc.body, got, tc.verdict, tc.rule)
		}
	}
}

// The model router's own errors pass through the Intutic proxy too: they are not its decisions.
func TestAnUpstreamErrorThatIsNoIntuticRefusalIsNotRecorded(t *testing.T) {
	p, events := intuticProxy(t, true, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"message":"invalid key","type":"auth_error"}}`)
	})
	call(p, "s3")
	if got := events(); len(got) != 0 {
		t.Errorf("audit = %+v, want none", got)
	}
}

// Only a guardian whose upstream is the Intutic proxy believes its headers.
func TestRefusalHeadersAreIgnoredWithoutTheIntuticProxy(t *testing.T) {
	p, events := intuticProxy(t, false, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Intutic-Refusal", "TOOL_DENIED")
		_, _ = io.WriteString(w, `{}`)
	})
	call(p, "s4")
	if got := events(); len(got) != 0 {
		t.Errorf("audit = %+v, want none", got)
	}
}

func TestAStreamedIntuticRefusalIsRecordedAndPassedThrough(t *testing.T) {
	const stream = ": keepalive\n\n" +
		`: intutic-refusal {"code":"TOOL_DENIED","message":"[Intutic] Blocked tool call: reverse.","rule":"deny_tools.reverse"}` + "\n\n" +
		`data: {"choices":[{"delta":{"content":"[Intutic] Blocked tool call: reverse."}}]}` + "\n\n" +
		"data: [DONE]\n\n"
	p, events := intuticProxy(t, true, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		// Written a few bytes at a time, so the marker line spans reads.
		for b := []byte(stream); len(b) > 0; {
			n := min(7, len(b))
			_, _ = w.Write(b[:n])
			w.(http.Flusher).Flush()
			b = b[n:]
		}
	})
	rec := call(p, "s5")
	if rec.Body.String() != stream {
		t.Errorf("the stream changed on its way through:\n%q", rec.Body.String())
	}
	got := events()
	if len(got) != 1 || got[0].Rule != "intutic.deny_tools.reverse" || got[0].Verdict != "HIJACK" || got[0].Session != "s5" {
		t.Errorf("audit = %+v, want one HIJACK of intutic.deny_tools.reverse", got)
	}
}

func TestRefusalWatcherIgnoresLinesThatAreNoMarker(t *testing.T) {
	var found [][]byte
	long := ": " + strings.Repeat("x", maxMarkerLine+10)
	in := "data: : intutic-refusal {}\n" + long + "\n: intutic-refusal {\"code\":\"OUTPUT_DLP\"}\n"
	w := &refusalWatcher{ReadCloser: io.NopCloser(strings.NewReader(in)), found: func(p []byte) { found = append(found, bytes.Clone(p)) }}
	out, _ := io.ReadAll(w)
	if string(out) != in {
		t.Error("the watcher changed what it read")
	}
	if len(found) != 1 || string(found[0]) != `{"code":"OUTPUT_DLP"}` {
		t.Errorf("found %q, want only the marker line's JSON", found)
	}
}

func TestMapPolicyMarksTheIntuticProxysUpstream(t *testing.T) {
	for provider, want := range map[string]bool{"intutic": false, IntuticProxyProviderName: true} {
		gp := platformv1beta1.GuardrailPolicy{Spec: platformv1beta1.GuardrailPolicySpec{Provider: provider}}
		cfg, err := MapPolicy(gp)
		if err != nil || cfg.Intutic != want {
			t.Errorf("provider %s: Intutic = %v (%v), want %v", provider, cfg.Intutic, err, want)
		}
	}
}

func TestTheIntuticProxyContainerListensOnLocalhostBesideTheGuardian(t *testing.T) {
	c := (&IntuticProxy{ProxyImage: "ghcr.io/intutic/intutic-proxy:dev"}).RenderProxyContainer(IntuticRelayURL)
	env := map[string]string{}
	for _, e := range c.Env {
		env[e.Name] = e.Value
	}
	if env["UPSTREAM_URL"] != IntuticRelayURL || env["INTUTIC_PROXY_BIND"] != "127.0.0.1" || env["PORT"] != "4100" {
		t.Errorf("env = %v", env)
	}
	if IntuticProxyURL != "http://127.0.0.1:4100" || IntuticRelayURL != "http://127.0.0.1:4101" ||
		IntuticProxyPort == SidecarPort || IntuticProxyPort == EgressPort || IntuticRelayPort == SidecarPort || IntuticRelayPort == EgressPort {
		t.Errorf("the Intutic proxy's port %d must be its own in the guardian's pod", IntuticProxyPort)
	}
	if vols := IntuticVolumes(""); vols[0].EmptyDir == nil || vols[1].EmptyDir.SizeLimit == nil {
		t.Errorf("with no SOPs the volume is an empty directory, and the home is bounded: %+v", vols)
	}
	if vols := IntuticVolumes("sops"); vols[0].ConfigMap == nil || vols[0].ConfigMap.Name != "sops" {
		t.Errorf("the SOPs volume is the ConfigMap: %+v", vols[0])
	}
}

// The Intutic proxy files each call under x-session-id: the platform's session, so its loop
// detectors see one conversation's tool calls, not every conversation's.
func TestTheIntuticProxyIsToldTheSession(t *testing.T) {
	var got string
	p, _ := intuticProxy(t, true, func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-Session-Id")
		_, _ = io.WriteString(w, `{}`)
	})
	call(p, "session-7")
	if got != "session-7" {
		t.Errorf("x-session-id = %q, want the platform's session", got)
	}
}

// The guardian names each call's model so the Intutic proxy, which picks a provider from the
// name, forwards it in the wire it came in on, and its relay restores the name for the router.
// fakeIntutic routes as Intutic 3.0.5 does (get_model_provider, wire_route): it forwards a call
// whose model's provider speaks the call's wire, with the caller's headers, and refuses the rest.
func TestTheRelayGivesTheRouterTheModelTheHarnessNamed(t *testing.T) {
	var gotModel, gotRelay string
	router := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Model string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel, gotRelay = body.Model, r.Header.Get(intuticRelayHeader)
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	var p *Proxy
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { p.IntuticRelay(router.URL).ServeHTTP(w, r) }))
	t.Cleanup(relay.Close)
	fakeIntutic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct{ Model string }
		_ = json.Unmarshal(body, &req)
		m := strings.ToLower(req.Model)
		anthropic := strings.Contains(m, "claude")
		native := anthropic == strings.HasPrefix(r.URL.Path, "/v1/messages") &&
			!strings.Contains(m, "gemini") && !strings.Contains(m, "/")
		if !native {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"type":"unsupported_route"}}`)
			return
		}
		fwd, _ := http.NewRequest(r.Method, relay.URL+r.URL.Path, bytes.NewReader(body))
		fwd.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(fwd)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(fakeIntutic.Close)
	p = NewProxy(fakeIntutic.URL, testUpstreamKey, Config{Intutic: true})

	for _, tc := range []struct{ path, model string }{
		{"/v1/messages", "mockllm"},                    // Claude Code on a model named otherwise
		{"/v1/responses", "claude-sonnet-5-5"},         // Codex on a Claude model
		{"/v1/chat/completions", "claude-sonnet-5-5"},  // a framework on a Claude model
		{"/v1/chat/completions", "gemini-2.5-flash"},   // … on a Gemini model
		{"/v1/chat/completions", "vertex/claude-opus"}, // … on a router name with a cloud's prefix
	} {
		gotModel, gotRelay = "", ""
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{"model":"`+tc.model+`","input":"hi"}`))
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || gotModel != tc.model || gotRelay != "" {
			t.Errorf("%s %s: status %d, the router got model %q (relay header %q): %s", tc.path, tc.model, rec.Code, gotModel, gotRelay, rec.Body)
		}
	}
}

// The relay is on the pod's localhost, which the harness shares: a call without the guardian's
// token, the harness's own, is refused, so the harness cannot reach the router around both proxies.
func TestTheRelayRefusesACallWithoutTheGuardiansToken(t *testing.T) {
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the router was called")
	}))
	t.Cleanup(router.Close)
	p := NewProxy("http://127.0.0.1:1", testUpstreamKey, Config{Intutic: true})
	for _, token := range []string{"", "guess"} {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"agentidp-6d"}`))
		if token != "" {
			req.Header.Set(intuticRelayHeader, token)
		}
		rec := httptest.NewRecorder()
		p.IntuticRelay(router.URL).ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("token %q: status %d, want 403", token, rec.Code)
		}
	}
}

func TestIntuticAliasesRoundTrip(t *testing.T) {
	for _, model := range []string{"mockllm", "claude-sonnet-5-5", "bedrock/us.anthropic.claude-sonnet-4-5-20250929-v1:0", "qwen3:32b"} {
		for _, path := range []string{"/v1/messages", "/v1/chat/completions", "/v1/responses"} {
			alias := intuticAlias(path, model)
			if got := intuticModelName(alias); got != model {
				t.Errorf("%s %s: %q restores to %q", path, model, alias, got)
			}
			claude := strings.Contains(alias, "claude")
			if claude != (path == "/v1/messages") || strings.Contains(alias, "gemini") || strings.Contains(alias, "/") {
				t.Errorf("%s %s: alias %q names another wire's provider", path, model, alias)
			}
		}
	}
	if got := intuticModelName("mockllm"); got != "mockllm" {
		t.Errorf("a name that is no alias came back as %q", got)
	}
	if got := string(renameModel([]byte(`not json`), strings.ToUpper)); got != "not json" {
		t.Errorf("a body that is no JSON changed: %q", got)
	}
}

// The kubelet probes the gates on the pod's IP, where only their health endpoint listens: the
// check endpoint answers on localhost alone.
func TestTheGatesAreProbedOnTheirHealthPort(t *testing.T) {
	c := (&IntuticProxy{GatesImage: "ghcr.io/intutic/intutic-gates:dev"}).RenderGatesContainer("http://127.0.0.1:4000")
	if c.ReadinessProbe == nil || c.ReadinessProbe.HTTPGet.Port.IntVal != IntuticGatesHealthPort || IntuticGatesHealthPort == IntuticGatePort {
		t.Errorf("probe = %+v, want /healthz on %d, apart from the check endpoint's %d", c.ReadinessProbe, IntuticGatesHealthPort, IntuticGatePort)
	}
}
