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
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/guardrails"
)

// The "intutic-proxy" provider is the guardian with Intutic's own proxy (github.com/intutic/intutic
// packages/proxy, images/intutic-proxy) beside it in the same pod: the guardian keeps the
// credential, its DLP, breakers, holds and session metering, and forwards every model call to
// the Intutic proxy on localhost, which applies the policy's SOPs, its DLP and detectors and
// forwards to the model router. The Intutic proxy runs standalone: no control plane, its rules
// from the SOP files alone.
const (
	IntuticProxyProviderName  = "intutic-proxy"
	IntuticProxyPort          = 4100
	IntuticProxyContainerName = "intutic-proxy"
	// IntuticSOPsVolumeName/IntuticSOPsMountPath: the policy's SOPs ConfigMap, where the image's
	// INTUTIC_SOPS_DIR points.
	IntuticSOPsVolumeName = "intutic-sops"
	IntuticSOPsMountPath  = "/etc/intutic-sops"
	// IntuticHomeVolumeName/IntuticHomeMountPath: the proxy's home (~/.intutic: its CA, tool
	// pins and local trace logs, which the image's entrypoint keeps to two days).
	IntuticHomeVolumeName = "intutic-home"
	IntuticHomeMountPath  = "/home/intutic"
	// IntuticRelayPort is the guardian's relay, the Intutic proxy's UPSTREAM_URL: it restores
	// each call's model name (intuticAlias) and forwards it to the model router.
	IntuticRelayPort = 4101
	// IntuticGatesContainerName/IntuticGatePort: the tool-call gates' sidecar (images/intutic-gates)
	// and its check endpoint on the pod's localhost, which the harness asks before each call to a
	// platform tool (INTUTIC_GATE_URL).
	IntuticGatesContainerName = "intutic-gates"
	IntuticGatePort           = 4102
	// IntuticGatesHealthPort is the sidecar's /healthz on the pod's IP, for the kubelet's probe:
	// the check endpoint itself answers only on localhost.
	IntuticGatesHealthPort = 4103
	// IntuticGatesVolumeName/IntuticGatesMountPath: the gates' workspace and home (the compiled
	// policy snapshot, the approvals cache), which the harness container mounts too.
	IntuticGatesVolumeName = "intutic-gates"
	IntuticGatesMountPath  = "/var/run/intutic"
	// IntuticGatesHomePath is the gates' home in it, where `intutic gates install` writes a coding
	// CLI's hook config, and IntuticGatesEventsPath the hook scripts' events directory (their
	// review requests), a volume of its own the harness writes too: the rest the harness reads only.
	// It is mounted beside the gates' volume, not in it, where the runtime would make its parents
	// as root; the sidecar links it into the workspace.
	IntuticGatesHomePath    = IntuticGatesMountPath + "/home"
	IntuticGatesEventsPath  = "/var/run/intutic-events"
	IntuticEventsVolumeName = "intutic-events"
	// IntuticGatesAPIKey is the token the gates present to their control plane, the guardian. The
	// guardian takes any: what the gates can do there (record a hold, report a decision) is no
	// more than the harness beside them could, and an approval comes only from an ApprovalRequest.
	IntuticGatesAPIKey = "agentidp-gates"
)

// IntuticProxyURL is where the guardian reaches the Intutic proxy in its pod, and
// IntuticRelayURL where the Intutic proxy reaches the guardian's relay.
var (
	IntuticProxyURL = fmt.Sprintf("http://127.0.0.1:%d", IntuticProxyPort)
	IntuticRelayURL = fmt.Sprintf("http://127.0.0.1:%d", IntuticRelayPort)
)

// IntuticProxy is the "intutic-proxy" GuardrailProvider: the guardian (Intutic, embedded) with
// the Intutic proxy container rendered beside it, and its tool-call gates in the sandbox.
type IntuticProxy struct {
	Intutic
	// ProxyImage is the Intutic proxy image (images/intutic-proxy).
	ProxyImage string
	// GatesImage is the tool-call gates' image (images/intutic-gates); empty, the provider's
	// policies cannot ask for intutic.toolGates.
	GatesImage string
}

// IntuticGateURL is where the harness asks the gates about a call (INTUTIC_GATE_URL).
var IntuticGateURL = fmt.Sprintf("http://127.0.0.1:%d/check", IntuticGatePort)

var _ guardrails.Provider = (*IntuticProxy)(nil)

func (p *IntuticProxy) Name() string { return IntuticProxyProviderName }

// MapPolicy is the guardian's, which knows the provider from gp (Config.Intutic).
func (p *IntuticProxy) MapPolicy(gp platformv1beta1.GuardrailPolicy) (guardrails.GuardrailConfig, error) {
	return p.Intutic.MapPolicy(gp)
}

// RenderProxyContainer is the Intutic proxy container: on localhost only, forwarding to
// upstreamURL (the guardian's relay, IntuticRelayURL), its SOPs and home from the volumes
// IntuticVolumes names. Its local daily spend cap is off: budgets are the router's and the
// guardian's.
func (p *IntuticProxy) RenderProxyContainer(upstreamURL string) corev1.Container {
	return corev1.Container{
		Name:  IntuticProxyContainerName,
		Image: p.ProxyImage,
		Env: []corev1.EnvVar{
			{Name: "UPSTREAM_URL", Value: upstreamURL},
			{Name: "INTUTIC_PROXY_BIND", Value: "127.0.0.1"},
			{Name: "PORT", Value: fmt.Sprint(IntuticProxyPort)},
			{Name: "INTUTIC_LOCAL_BUDGET_ENFORCE", Value: "0"},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: IntuticSOPsVolumeName, MountPath: IntuticSOPsMountPath, ReadOnly: true},
			{Name: IntuticHomeVolumeName, MountPath: IntuticHomeMountPath},
		},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
		},
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: boolPtr(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			ReadOnlyRootFilesystem:   boolPtr(true),
		},
	}
}

// RenderGatesContainer is the tool-call gates' sidecar: Intutic's gates compiled from the SOPs
// (mounted as the proxy's are), their check endpoint on localhost, and controlPlaneURL the
// guardian that records their holds and decisions: the sidecar's, or a vendor-hosted agent's
// egress gateway.
func (p *IntuticProxy) RenderGatesContainer(controlPlaneURL string) corev1.Container {
	return p.RenderHookGatesContainer(controlPlaneURL, "")
}

// RenderHookGatesContainer is RenderGatesContainer for a harness whose coding CLI's own tools
// Intutic's hook gate covers too: hooks is Intutic's name for the CLI (claude-code, codex, ...),
// whose hook gate the sidecar installs.
func (p *IntuticProxy) RenderHookGatesContainer(controlPlaneURL, hooks string) corev1.Container {
	env := []corev1.EnvVar{
		{Name: "INTUTIC_CONTROL_PLANE_URL", Value: controlPlaneURL},
		{Name: "INTUTIC_API_KEY", Value: IntuticGatesAPIKey},
		{Name: "INTUTIC_GATE_PORT", Value: fmt.Sprint(IntuticGatePort)},
		{Name: "INTUTIC_GATES_DIR", Value: IntuticGatesMountPath},
		{Name: "INTUTIC_SOPS_DIR", Value: IntuticSOPsMountPath},
		{Name: "INTUTIC_GATES_EVENTS_DIR", Value: IntuticGatesEventsPath},
	}
	if hooks != "" {
		env = append(env, corev1.EnvVar{Name: "INTUTIC_GATES_HOOKS", Value: hooks})
	}
	return corev1.Container{
		Name:  IntuticGatesContainerName,
		Image: p.GatesImage,
		Env:   env,
		VolumeMounts: []corev1.VolumeMount{
			{Name: IntuticSOPsVolumeName, MountPath: IntuticSOPsMountPath, ReadOnly: true},
			{Name: IntuticGatesVolumeName, MountPath: IntuticGatesMountPath},
			{Name: IntuticEventsVolumeName, MountPath: IntuticGatesEventsPath},
		},
		// Not ready until the SOPs are compiled: a pod whose gates are not is not sent turns.
		ReadinessProbe: &corev1.Probe{
			ProbeHandler:  corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(IntuticGatesHealthPort)}},
			PeriodSeconds: 2,
		},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
		},
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: boolPtr(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			ReadOnlyRootFilesystem:   boolPtr(true),
		},
	}
}

// IntuticGatesVolumes are the gates' workspace and home and their hook scripts' events directory,
// shared with the harness container.
func IntuticGatesVolumes() []corev1.Volume {
	size, events := resource.MustParse("64Mi"), resource.MustParse("16Mi")
	return []corev1.Volume{
		{Name: IntuticGatesVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &size}}},
		{Name: IntuticEventsVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &events}}},
	}
}

// IntuticHookEnv is a coding CLI's environment for the hook gate the sidecar installed: where its
// hook config is (for the harness shim to link it, arc_shim.link_intutic_hooks), and the policy
// snapshot and approvals the hook scripts read, which are the gates', not in the CLI's home.
func IntuticHookEnv() []corev1.EnvVar {
	hooks := IntuticGatesHomePath + "/.intutic/hooks"
	return []corev1.EnvVar{
		{Name: "AGENTIDP_INTUTIC_HOOKS_HOME", Value: IntuticGatesHomePath},
		{Name: "INTUTIC_SNAPSHOT_RULES", Value: hooks + "/policy-snapshot.rules"},
		{Name: "INTUTIC_APPROVED_BYPASSES", Value: hooks + "/approved-bypasses.jsonl"},
	}
}

// IntuticSOPsVolume is the policy's SOPs, for the proxy and the gates: the ConfigMap, or (none
// named) an empty directory, which enforces no SOP.
func IntuticSOPsVolume(sopsConfigMap string) corev1.Volume {
	sops := corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
	if sopsConfigMap != "" {
		sops = corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: sopsConfigMap},
		}}
	}
	return corev1.Volume{Name: IntuticSOPsVolumeName, VolumeSource: sops}
}

// IntuticVolumes are the Intutic proxy container's volumes: the SOPs ConfigMap (none named, an
// empty directory: no SOP is in force) and its home, bounded by the entrypoint's pruning.
func IntuticVolumes(sopsConfigMap string) []corev1.Volume {
	home := resource.MustParse("256Mi")
	return []corev1.Volume{
		IntuticSOPsVolume(sopsConfigMap),
		{Name: IntuticHomeVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &home}}},
	}
}

// Intutic's refusals, as its shared list names them (packages/shared-types/fixtures/
// refusal-codes.json, v3.0.5). One answered in band is a 200 whose body is the refusal, named by
// the x-intutic-refusal and x-intutic-refusal-rule headers or, on a stream, by an SSE comment
// line before it; the guardian records it as HIJACK (the model's answer replaced). The others
// are an error status whose error type (or code) is the refusal's code, recorded as Intutic's
// verdict: KILL, HOLD (a hold no one can approve standalone, so refused) or REASK.
const (
	intuticRefusalHeader     = "X-Intutic-Refusal"
	intuticRefusalRuleHeader = "X-Intutic-Refusal-Rule"
	intuticStreamMarker      = ": intutic-refusal "
	auditHijack              = "HIJACK"
	// intuticSessionHeader is the session the Intutic proxy files a call under (its docs:
	// integrations/langgraph, "x-session-id"); the guardian sets it to the platform's session.
	intuticSessionHeader = "X-Session-Id"
)

var intuticStatusRefusals = map[string]string{
	"policy_denied":             auditKill,
	"model_not_allowed":         auditKill,
	"LOOP_RUN_TERMINATED":       auditKill,
	"LOOP_RUN_PENDING_REVIEW":   "HOLD",
	"NODE_KIND_DENIED":          auditKill,
	"policy_held":               "HOLD",
	"policy_reask":              "REASK",
	"GOVERNANCE_UNAVAILABLE":    auditKill,
	"BUDGET_EXCEEDED":           auditKill,
	"OVERAGE_HARD_CAP_EXCEEDED": auditKill,
	"RATE_LIMITED":              auditKill,
	"COST_GATE_EXCEEDED":        auditKill,
	"dlp_policy_violation":      auditKill,
}

// intuticRuleID is the decision log's rule for an Intutic refusal: the rule Intutic names
// (deny_tools.reverse, guardrail.<id>), else its code.
func intuticRuleID(code, rule string) string {
	if rule != "" {
		return "intutic." + rule
	}
	return "intutic." + code
}

// auditIntuticResponse records the refusal a buffered answer from the Intutic proxy carries, if
// any. An unsupported_route answer is no decision but a harness the proxy cannot serve (the
// Gemini API, or a model API its name does not match): logged, so it is not mistaken for the
// model's error.
func (p *Proxy) auditIntuticResponse(resp *http.Response, body []byte, session string) {
	if code := resp.Header.Get(intuticRefusalHeader); code != "" && resp.StatusCode < http.StatusMultipleChoices {
		p.audit(AuditEvent{Rule: intuticRuleID(code, resp.Header.Get(intuticRefusalRuleHeader)), Verdict: auditHijack,
			Reason: "Intutic proxy refused the model's answer (" + code + ")", Direction: string(guardrails.DirectionResponse), Session: session})
		return
	}
	if resp.StatusCode < http.StatusBadRequest {
		return
	}
	var e struct {
		Error struct {
			Type    string `json:"type"`
			Code    any    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) != nil {
		return
	}
	code := e.Error.Type
	if _, ok := intuticStatusRefusals[code]; !ok {
		code, _ = e.Error.Code.(string)
	}
	if verdict, ok := intuticStatusRefusals[code]; ok {
		p.audit(AuditEvent{Rule: intuticRuleID(code, ""), Verdict: verdict, Reason: truncate(e.Error.Message, 300),
			Direction: string(guardrails.DirectionRequest), Session: session})
		return
	}
	if e.Error.Type == "unsupported_route" {
		log.Printf("guardian: the Intutic proxy does not serve %s: %s", resp.Request.URL.Path, e.Error.Message)
	}
}

// watchIntuticStream passes a streamed answer through unchanged, recording each refusal marker
// line the Intutic proxy put in it.
func (p *Proxy) watchIntuticStream(body io.ReadCloser, session string) io.ReadCloser {
	return &refusalWatcher{ReadCloser: body, found: func(payload []byte) {
		var r struct {
			Code    string `json:"code"`
			Rule    string `json:"rule"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(payload, &r)
		p.audit(AuditEvent{Rule: intuticRuleID(r.Code, r.Rule), Verdict: auditHijack,
			Reason: "Intutic proxy refused the model's answer (" + r.Code + ")", Direction: string(guardrails.DirectionResponse), Session: session})
	}}
}

// refusalWatcher reads through a stream, handing found the JSON of each line that starts with the
// refusal marker. It keeps only the current, unfinished line, up to maxMarkerLine bytes: a longer
// line is no marker the proxy writes.
type refusalWatcher struct {
	io.ReadCloser
	found func(payload []byte)
	line  []byte
	skip  bool
}

const maxMarkerLine = 64 << 10

func (w *refusalWatcher) Read(b []byte) (int, error) {
	n, err := w.ReadCloser.Read(b)
	for chunk := b[:n]; len(chunk) > 0; {
		i := bytes.IndexByte(chunk, '\n')
		if i < 0 {
			w.keep(chunk)
			break
		}
		w.keep(chunk[:i])
		if !w.skip && bytes.HasPrefix(w.line, []byte(intuticStreamMarker)) {
			w.found(bytes.TrimSpace(w.line[len(intuticStreamMarker):]))
		}
		w.line, w.skip = w.line[:0], false
		chunk = chunk[i+1:]
	}
	return n, err
}

func (w *refusalWatcher) keep(part []byte) {
	if w.skip {
		return
	}
	// Only a line that may still turn out to be a marker is worth keeping.
	if len(w.line)+len(part) > maxMarkerLine || (len(w.line) == 0 && len(part) > 0 && part[0] != ':') {
		w.line, w.skip = w.line[:0], true
		return
	}
	w.line = append(w.line, part...)
}

// The Intutic proxy picks a call's provider from its model's name (get_model_provider, 3.0.5):
// "claude" in it is Anthropic's, "gemini" Google's, a bedrock/, vertex/ or azure/ prefix a
// cloud's, anything else OpenAI's. A call in another provider's wire it translates (OpenAI's
// to Messages, losing a Responses call's input) or refuses (Messages for any other model), and
// a Gemini or cloud model it sends to that provider's own API, not to its upstream. So the
// guardian names every call's model for the wire it came in on: Messages as
// claude-agentidp-<hex>, the rest as agentidp-<hex>. Each then reaches the relay as it came,
// whatever the model, and the relay restores the name. The router, not the proxy, decides
// where the call goes, as it does without the proxy.
const (
	intuticAliasPrefix         = "agentidp-"
	intuticMessagesAliasPrefix = "claude-agentidp-"
	// intuticRelayHeader carries the guardian's relay token through the Intutic proxy, which
	// forwards a caller's headers: the relay serves no call without it, so nothing else in
	// the pod reaches the router through it.
	intuticRelayHeader = "X-Agentidp-Relay"
)

// intuticAlias is model's name for the Intutic proxy, for a call on path.
func intuticAlias(path, model string) string {
	prefix := intuticAliasPrefix
	if strings.HasPrefix(path, "/v1/messages") {
		prefix = intuticMessagesAliasPrefix
	}
	return prefix + hex.EncodeToString([]byte(model))
}

// intuticModelName is the model an alias names, or alias itself when it is none.
func intuticModelName(alias string) string {
	for _, prefix := range []string{intuticMessagesAliasPrefix, intuticAliasPrefix} {
		if h, ok := strings.CutPrefix(alias, prefix); ok {
			if b, err := hex.DecodeString(h); err == nil {
				return string(b)
			}
		}
	}
	return alias
}

// renameModel rewrites a JSON request body's top-level "model" with rename; a body that is no
// JSON object, or names no model, is returned as it is.
func renameModel(body []byte, rename func(string) string) []byte {
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil {
		return body
	}
	var model string
	if json.Unmarshal(fields["model"], &model) != nil || model == "" {
		return body
	}
	fields["model"], _ = json.Marshal(rename(model))
	out, err := json.Marshal(fields)
	if err != nil {
		return body
	}
	return out
}

// IntuticRelay is the handler the Intutic proxy forwards to (its UPSTREAM_URL, IntuticRelayURL):
// each call, carrying p's relay token, goes on to routerURL with its model's name restored and
// its answer relayed as it comes, streamed or not. The guardian checked the call before the
// Intutic proxy did, and checks the answer after it.
func (p *Proxy) IntuticRelay(routerURL string) http.Handler {
	router := strings.TrimRight(routerURL, "/")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get(intuticRelayHeader)), []byte(p.relayToken)) != 1 {
			writeError(w, http.StatusForbidden, "the relay serves only the Intutic proxy's calls from this guardian")
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxBufferedBody+1))
		if err != nil {
			writeError(w, http.StatusBadGateway, "reading request body: "+err.Error())
			return
		}
		body = renameModel(body, intuticModelName)
		req, err := http.NewRequestWithContext(r.Context(), r.Method, router+r.URL.RequestURI(), bytes.NewReader(body))
		if err != nil {
			writeError(w, http.StatusBadGateway, "building the router request: "+err.Error())
			return
		}
		req.Header = r.Header.Clone()
		req.Header.Del(intuticRelayHeader)
		req.ContentLength = int64(len(body))
		resp, err := p.upstreamClient().Do(req)
		if err != nil {
			writeError(w, http.StatusBadGateway, "router request failed: "+err.Error())
			return
		}
		defer func() { _ = resp.Body.Close() }()
		relayStreaming(w, resp)
	})
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}
