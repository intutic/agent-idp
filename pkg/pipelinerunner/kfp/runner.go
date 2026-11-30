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

// Package kfp implements pipelinerunner.Runner on Kubeflow Pipelines' v2beta1 REST API, with
// net/http only: its Go client would pull a newer Go and client-go into this module.
//
// A run is attributed to its owner by its display name (DisplayName): the API has no labels.
// Submit runs the named pipeline's latest version from its spec, inline, so that the tenant's
// Kueue queue label reaches every executor pod through the spec's Kubernetes platform config.
package kfp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/intutic/agent-idp/pkg/pipelinerunner"
)

// QueueLabel is the label Kueue admits a pod by.
const QueueLabel = "kueue.x-k8s.io/queue-name"

// maxDisplayName is the longest display name Kubeflow stores.
const maxDisplayName = 128

// Runner submits, finds, polls and terminates Kubeflow Pipelines runs.
type Runner struct {
	// Endpoint is the API server's base URL, e.g. http://ml-pipeline.kubeflow.svc:8888.
	Endpoint string
	// Parameters are the class's own run parameters, sent beside a run's where the pipeline
	// declares them; a run's own win.
	Parameters map[string]string
	// HTTP is the client; nil uses one with a 30-second timeout, trusting CAFile beside the
	// system's roots.
	HTTP *http.Client
	// TokenFile, when set, is a bearer token sent on every call, read each time (a projected
	// ServiceAccount token rotates): Data Science Pipelines' kube-rbac-proxy asks for one.
	TokenFile string
	// CAFile, when set, is a PEM bundle the client also trusts (OpenShift's service CA).
	CAFile string
}

var _ pipelinerunner.Runner = (*Runner)(nil)

// DisplayName is the run display name that attributes a run to owner. Kubeflow keeps 128
// characters: a longer one is hashed, still deterministic.
func DisplayName(owner pipelinerunner.OwnerRef) string {
	key := strings.Join([]string{"agentidp", strings.ToLower(owner.Kind), owner.Namespace, owner.Name, owner.UID}, "/")
	key = strings.TrimSuffix(key, "/")
	if len(key) <= maxDisplayName {
		return key
	}
	sum := sha256.Sum256([]byte(key))
	return "agentidp/" + strings.ToLower(owner.Kind) + "/" + hex.EncodeToString(sum[:])
}

// apiError is a non-2xx answer.
type apiError struct {
	status int
	body   string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("kubeflow pipelines answered %d: %s", e.status, e.body)
}

func (r *Runner) client() *http.Client {
	if r.HTTP != nil {
		return r.HTTP
	}
	c := &http.Client{Timeout: 30 * time.Second}
	if r.CAFile == "" {
		return c
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	if pem, err := os.ReadFile(r.CAFile); err == nil {
		pool.AppendCertsFromPEM(pem)
	}
	c.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
	return c
}

// call sends body (if any) as JSON and decodes a JSON answer into out (if any).
func (r *Runner) call(ctx context.Context, method, path string, query url.Values, body, out any) error {
	u := strings.TrimSuffix(r.Endpoint, "/") + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if r.TokenFile != "" {
		token, err := os.ReadFile(r.TokenFile)
		if err != nil {
			return fmt.Errorf("reading the API token: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	}
	resp, err := r.client().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return &apiError{status: resp.StatusCode, body: strings.TrimSpace(string(b))}
	}
	if out == nil || len(b) == 0 {
		return nil
	}
	return json.Unmarshal(b, out)
}

// Healthy reports whether the API server answers its health check.
func (r *Runner) Healthy(ctx context.Context) error {
	return r.call(ctx, http.MethodGet, "/apis/v2beta1/healthz", nil, nil, nil)
}

type pipeline struct {
	PipelineID string `json:"pipeline_id"`
}

type pipelineVersion struct {
	PipelineVersionID string         `json:"pipeline_version_id"`
	PipelineSpec      map[string]any `json:"pipeline_spec"`
}

type run struct {
	RunID       string `json:"run_id,omitempty"`
	DisplayName string `json:"display_name"`
	State       string `json:"state,omitempty"`
	Error       *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
	PipelineSpec  map[string]any `json:"pipeline_spec,omitempty"`
	RuntimeConfig *runtimeConfig `json:"runtime_config,omitempty"`
}

type runtimeConfig struct {
	Parameters map[string]any `json:"parameters"`
}

// latestSpec returns the spec of the named pipeline's newest version.
func (r *Runner) latestSpec(ctx context.Context, name string) (map[string]any, error) {
	var p pipeline
	if err := r.call(ctx, http.MethodGet, "/apis/v2beta1/pipelines/names/"+url.PathEscape(name), nil, nil, &p); err != nil {
		return nil, fmt.Errorf("finding pipeline %q: %w", name, err)
	}
	var versions struct {
		PipelineVersions []pipelineVersion `json:"pipeline_versions"`
	}
	q := url.Values{"sort_by": {"created_at desc"}, "page_size": {"1"}}
	if err := r.call(ctx, http.MethodGet, "/apis/v2beta1/pipelines/"+url.PathEscape(p.PipelineID)+"/versions", q, nil, &versions); err != nil {
		return nil, fmt.Errorf("listing versions of pipeline %q: %w", name, err)
	}
	if len(versions.PipelineVersions) == 0 || versions.PipelineVersions[0].PipelineSpec == nil {
		return nil, fmt.Errorf("pipeline %q has no version with a spec", name)
	}
	return versions.PipelineVersions[0].PipelineSpec, nil
}

// Submit runs the latest version of the pipeline named templateRef with params (their hyphens
// as underscores, only those it declares), attributed to owner by its display name.
func (r *Runner) Submit(ctx context.Context, templateRef string, params map[string]string, owner pipelinerunner.OwnerRef,
	opts pipelinerunner.SubmitOptions) (pipelinerunner.RunRef, error) {
	stored, err := r.latestSpec(ctx, templateRef)
	if err != nil {
		return pipelinerunner.RunRef{}, err
	}
	spec, platform := splitSpec(stored)
	values, err := runParameters(spec, r.Parameters, params)
	if err != nil {
		return pipelinerunner.RunRef{}, fmt.Errorf("pipeline %q: %w", templateRef, err)
	}
	if opts.QueueName != "" {
		platform = labelExecutors(spec, platform, map[string]string{QueueLabel: opts.QueueName})
	}
	inline := map[string]any{"pipeline_spec": spec}
	if platform != nil {
		inline["platform_spec"] = platform
	}
	in := run{DisplayName: DisplayName(owner), PipelineSpec: inline, RuntimeConfig: &runtimeConfig{Parameters: values}}
	var out run
	if err := r.call(ctx, http.MethodPost, "/apis/v2beta1/runs", nil, in, &out); err != nil {
		return pipelinerunner.RunRef{}, fmt.Errorf("creating a run of pipeline %q: %w", templateRef, err)
	}
	return pipelinerunner.RunRef{Name: out.RunID}, nil
}

// splitSpec separates a stored spec into the pipeline spec and its platform spec: a version
// compiled with a platform config is stored as {pipeline_spec, platform_spec}.
func splitSpec(stored map[string]any) (map[string]any, map[string]any) {
	if ps, ok := stored["pipeline_spec"].(map[string]any); ok {
		platform, _ := stored["platform_spec"].(map[string]any)
		return ps, platform
	}
	return stored, nil
}

// runParameters converts the class's and the run's parameters for the pipeline's declared
// root inputs: hyphens become underscores, inputs it does not declare are dropped (a build's
// parameters vary by method), and each value takes its declared type. The run's win.
func runParameters(spec map[string]any, class, run map[string]string) (map[string]any, error) {
	declared := nested(spec, "root", "inputDefinitions", "parameters")
	out := map[string]any{}
	for _, src := range []map[string]string{class, run} {
		for k, v := range src {
			name := strings.ReplaceAll(k, "-", "_")
			def, ok := declared[name].(map[string]any)
			if !ok {
				continue
			}
			typed, err := typedValue(v, fmt.Sprint(def["parameterType"]))
			if err != nil {
				return nil, fmt.Errorf("parameter %s: %w", name, err)
			}
			out[name] = typed
		}
	}
	return out, nil
}

// typedValue converts a string parameter to the JSON value of a pipeline parameter type.
func typedValue(v, typ string) (any, error) {
	switch typ {
	case "NUMBER_INTEGER":
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n, nil
		}
		f, err := strconv.ParseFloat(v, 64) // "30.0", as compiled defaults are written
		if err != nil || f != math.Trunc(f) {
			return nil, fmt.Errorf("%q is not an integer", v)
		}
		return int64(f), nil
	case "NUMBER_DOUBLE":
		return strconv.ParseFloat(v, 64)
	case "BOOLEAN":
		return strconv.ParseBool(v)
	case "STRUCT", "LIST":
		var out any
		if err := json.Unmarshal([]byte(v), &out); err != nil {
			return nil, fmt.Errorf("%s value is not JSON: %w", typ, err)
		}
		return out, nil
	default:
		return v, nil
	}
}

// labelExecutors adds labels to every executor's pod metadata in the Kubernetes platform spec,
// creating the platform spec and the executor configs it lacks.
func labelExecutors(spec, platform map[string]any, labels map[string]string) map[string]any {
	if platform == nil {
		platform = map[string]any{}
	}
	executors := ensure(platform, "platforms", "kubernetes", "deploymentSpec", "executors")
	for name := range nested(spec, "deploymentSpec", "executors") {
		cfg, ok := executors[name].(map[string]any)
		if !ok {
			cfg = map[string]any{}
			executors[name] = cfg
		}
		l := ensure(cfg, "podMetadata", "labels")
		for k, v := range labels {
			l[k] = v
		}
	}
	return platform
}

// nested returns the map at path, or nil.
func nested(m map[string]any, path ...string) map[string]any {
	for _, k := range path {
		next, ok := m[k].(map[string]any)
		if !ok {
			return nil
		}
		m = next
	}
	return m
}

// ensure returns the map at path, creating the maps it lacks.
func ensure(m map[string]any, path ...string) map[string]any {
	for _, k := range path {
		next, ok := m[k].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[k] = next
		}
		m = next
	}
	return m
}

// FindByOwner returns the newest run whose display name attributes it to owner.
func (r *Runner) FindByOwner(ctx context.Context, owner pipelinerunner.OwnerRef) (pipelinerunner.RunRef, bool, error) {
	filter, err := json.Marshal(map[string]any{"predicates": []map[string]any{{
		"key": "display_name", "operation": "EQUALS", "string_value": DisplayName(owner),
	}}})
	if err != nil {
		return pipelinerunner.RunRef{}, false, err
	}
	q := url.Values{"filter": {string(filter)}, "sort_by": {"created_at desc"}, "page_size": {"1"}}
	var list struct {
		Runs []run `json:"runs"`
	}
	if err := r.call(ctx, http.MethodGet, "/apis/v2beta1/runs", q, nil, &list); err != nil {
		return pipelinerunner.RunRef{}, false, fmt.Errorf("listing runs: %w", err)
	}
	if len(list.Runs) == 0 {
		return pipelinerunner.RunRef{}, false, nil
	}
	return pipelinerunner.RunRef{Name: list.Runs[0].RunID}, true, nil
}

// Status maps the run's state: SUCCEEDED; FAILED, CANCELED and SKIPPED are Failed; an empty or unknown
// state is Pending, never Failed, which is final for a build.
func (r *Runner) Status(ctx context.Context, ref pipelinerunner.RunRef) (pipelinerunner.Phase, string, error) {
	var out run
	if err := r.call(ctx, http.MethodGet, "/apis/v2beta1/runs/"+url.PathEscape(ref.Name), nil, nil, &out); err != nil {
		return "", "", fmt.Errorf("reading run %s: %w", ref.Name, err)
	}
	msg := ""
	if out.Error != nil {
		msg = out.Error.Message
	}
	switch out.State {
	case "SUCCEEDED":
		return pipelinerunner.PhaseSucceeded, msg, nil
	case "FAILED", "CANCELED", "SKIPPED":
		if msg == "" {
			msg = "run " + strings.ToLower(out.State)
		}
		return pipelinerunner.PhaseFailed, msg, nil
	case "RUNNING", "CANCELING", "PAUSED":
		return pipelinerunner.PhaseRunning, msg, nil
	default:
		return pipelinerunner.PhasePending, msg, nil
	}
}

// Outputs returns none: a build's exports are read from the model store, not from its run.
func (r *Runner) Outputs(context.Context, pipelinerunner.RunRef) (map[string]string, error) {
	return map[string]string{}, nil
}

// Cancel terminates the run. A run already finished, or gone, is not an error.
func (r *Runner) Cancel(ctx context.Context, ref pipelinerunner.RunRef) error {
	err := r.call(ctx, http.MethodPost, "/apis/v2beta1/runs/"+url.PathEscape(ref.Name)+":terminate", nil, nil, nil)
	if e, ok := err.(*apiError); ok && (e.status == http.StatusNotFound || e.status == http.StatusBadRequest) {
		return nil
	}
	return err
}
