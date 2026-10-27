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
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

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
)

// IntuticProxyURL is where the guardian reaches the Intutic proxy in its pod.
var IntuticProxyURL = fmt.Sprintf("http://127.0.0.1:%d", IntuticProxyPort)

// IntuticProxy is the "intutic-proxy" GuardrailProvider: the guardian (Intutic, embedded) with
// the Intutic proxy container rendered beside it.
type IntuticProxy struct {
	Intutic
	// ProxyImage is the Intutic proxy image (images/intutic-proxy).
	ProxyImage string
}

var _ guardrails.Provider = (*IntuticProxy)(nil)

func (p *IntuticProxy) Name() string { return IntuticProxyProviderName }

// MapPolicy is the guardian's, which knows the provider from gp (Config.Intutic).
func (p *IntuticProxy) MapPolicy(gp platformv1beta1.GuardrailPolicy) (guardrails.GuardrailConfig, error) {
	return p.Intutic.MapPolicy(gp)
}

// RenderProxyContainer is the Intutic proxy container: on localhost only, forwarding to
// upstreamURL (the model router's origin), its SOPs and home from the volumes IntuticVolumes
// names. Its local daily spend cap is off: budgets are the router's and the guardian's.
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

// IntuticVolumes are the Intutic proxy container's volumes: the SOPs ConfigMap (none named, an
// empty directory: no SOP is in force) and its home, bounded by the entrypoint's pruning.
func IntuticVolumes(sopsConfigMap string) []corev1.Volume {
	sops := corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
	if sopsConfigMap != "" {
		sops = corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: sopsConfigMap},
		}}
	}
	home := resource.MustParse("256Mi")
	return []corev1.Volume{
		{Name: IntuticSOPsVolumeName, VolumeSource: sops},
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

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}
