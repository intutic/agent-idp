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

package kfp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/intutic/agent-idp/pkg/pipelinerunner"
)

// fakeKFP serves the endpoints the runner calls and records the runs created.
type fakeKFP struct {
	stored  map[string]any
	created []map[string]any
	runs    map[string]map[string]any
	filters []string
	killed  []string
}

func (f *fakeKFP) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /apis/v2beta1/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "{}") })
	mux.HandleFunc("GET /apis/v2beta1/pipelines/names/{name}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("name") != "finetune" {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"pipeline_id": "p1"})
	})
	mux.HandleFunc("GET /apis/v2beta1/pipelines/p1/versions", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("sort_by") != "created_at desc" {
			t.Errorf("versions sorted by %q", r.URL.Query().Get("sort_by"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"pipeline_versions": []any{map[string]any{"pipeline_version_id": "v2", "pipeline_spec": f.stored}}})
	})
	mux.HandleFunc("POST /apis/v2beta1/runs", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.created = append(f.created, body)
		_ = json.NewEncoder(w).Encode(map[string]any{"run_id": "r1", "display_name": body["display_name"]})
	})
	mux.HandleFunc("GET /apis/v2beta1/runs", func(w http.ResponseWriter, r *http.Request) {
		f.filters = append(f.filters, r.URL.Query().Get("filter"))
		var runs []any
		if strings.Contains(r.URL.Query().Get("filter"), "/b1/uid-1") {
			runs = []any{map[string]any{"run_id": "r2"}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"runs": runs})
	})
	mux.HandleFunc("GET /apis/v2beta1/runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(f.runs[r.PathValue("id")])
	})
	mux.HandleFunc("POST /apis/v2beta1/runs/{action}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := strings.CutSuffix(r.PathValue("action"), ":terminate")
		if !ok || f.runs[id] == nil {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		f.killed = append(f.killed, id)
	})
	return mux
}

func spec() map[string]any {
	return map[string]any{
		"pipelineInfo": map[string]any{"name": "finetune"},
		"deploymentSpec": map[string]any{"executors": map[string]any{
			"exec-train": map[string]any{}, "exec-publish": map[string]any{}}},
		"root": map[string]any{"inputDefinitions": map[string]any{"parameters": map[string]any{
			"export_prefix": map[string]any{"parameterType": "STRING"},
			"export_count":  map[string]any{"parameterType": "NUMBER_INTEGER"},
			"bucket":        map[string]any{"parameterType": "STRING"},
			"dry_run":       map[string]any{"parameterType": "BOOLEAN"},
		}}},
	}
}

var owner = pipelinerunner.OwnerRef{Kind: "ModelBuild", Namespace: "team-a", Name: "b1", UID: "uid-1"}

func TestSubmit_InlineSpecWithQueueLabelAndTypedParameters(t *testing.T) {
	f := &fakeKFP{stored: map[string]any{
		"pipeline_spec": spec(),
		"platform_spec": map[string]any{"platforms": map[string]any{"kubernetes": map[string]any{
			"deploymentSpec": map[string]any{"executors": map[string]any{
				"exec-train": map[string]any{"secretAsEnv": []any{map[string]any{"secretName": "store"}}}}}}}},
	}}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	r := &Runner{Endpoint: srv.URL + "/", Parameters: map[string]string{"bucket": "models", "export-count": "9"}}

	ref, err := r.Submit(context.Background(), "finetune", map[string]string{
		"export-prefix": "builds/team-a/b1", "export-count": "2", "dry-run": "true", "method": "lora",
	}, owner, pipelinerunner.SubmitOptions{QueueName: "tenant-a"})
	if err != nil {
		t.Fatal(err)
	}
	if ref.Name != "r1" || len(f.created) != 1 {
		t.Fatalf("ref %+v, created %d runs", ref, len(f.created))
	}
	body := f.created[0]
	if body["display_name"] != "agentidp/modelbuild/team-a/b1/uid-1" {
		t.Errorf("display_name %v", body["display_name"])
	}
	params := body["runtime_config"].(map[string]any)["parameters"].(map[string]any)
	want := map[string]any{"export_prefix": "builds/team-a/b1", "export_count": float64(2), "bucket": "models", "dry_run": true}
	if len(params) != len(want) {
		t.Errorf("parameters %v, want %v (undeclared ones dropped, the run's winning)", params, want)
	}
	for k, v := range want {
		if params[k] != v {
			t.Errorf("parameter %s = %#v, want %#v", k, params[k], v)
		}
	}
	inline := body["pipeline_spec"].(map[string]any)
	if inline["pipeline_spec"].(map[string]any)["pipelineInfo"] == nil {
		t.Errorf("pipeline_spec not inlined: %v", inline)
	}
	executors := nested(inline["platform_spec"].(map[string]any), "platforms", "kubernetes", "deploymentSpec", "executors")
	for _, name := range []string{"exec-train", "exec-publish"} {
		cfg := executors[name].(map[string]any)
		labels := cfg["podMetadata"].(map[string]any)["labels"].(map[string]any)
		if labels[QueueLabel] != "tenant-a" {
			t.Errorf("%s labels %v", name, labels)
		}
	}
	if executors["exec-train"].(map[string]any)["secretAsEnv"] == nil {
		t.Errorf("the stored platform config was dropped: %v", executors["exec-train"])
	}
}

func TestSubmit_SpecWithoutPlatformAndNoQueue(t *testing.T) {
	f := &fakeKFP{stored: spec()}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	r := &Runner{Endpoint: srv.URL}
	if _, err := r.Submit(context.Background(), "finetune", map[string]string{"export-count": "1"}, owner, pipelinerunner.SubmitOptions{}); err != nil {
		t.Fatal(err)
	}
	inline := f.created[0]["pipeline_spec"].(map[string]any)
	if _, ok := inline["platform_spec"]; ok {
		t.Errorf("platform_spec added with no queue: %v", inline["platform_spec"])
	}
}

func TestSubmit_Errors(t *testing.T) {
	f := &fakeKFP{stored: spec()}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	r := &Runner{Endpoint: srv.URL}
	if _, err := r.Submit(context.Background(), "missing", nil, owner, pipelinerunner.SubmitOptions{}); err == nil || !strings.Contains(err.Error(), `"missing"`) {
		t.Errorf("missing pipeline: %v", err)
	}
	_, err := r.Submit(context.Background(), "finetune", map[string]string{"export-count": "two"}, owner, pipelinerunner.SubmitOptions{})
	if err == nil || !strings.Contains(err.Error(), "export_count") {
		t.Errorf("untyped parameter: %v", err)
	}
	if len(f.created) != 0 {
		t.Errorf("created %d runs on errors", len(f.created))
	}
	for in, want := range map[string]any{"30": int64(30), "30.0": int64(30)} {
		if got, err := typedValue(in, "NUMBER_INTEGER"); err != nil || got != want {
			t.Errorf("integer %q: %v %v", in, got, err)
		}
	}
	if _, err := typedValue("2.5", "NUMBER_INTEGER"); err == nil {
		t.Error("2.5 taken as an integer")
	}
}

func TestFindByOwner(t *testing.T) {
	f := &fakeKFP{}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	r := &Runner{Endpoint: srv.URL}
	ref, found, err := r.FindByOwner(context.Background(), owner)
	if err != nil || !found || ref.Name != "r2" {
		t.Fatalf("found %v %+v %v", found, ref, err)
	}
	if !strings.Contains(f.filters[0], `"key":"display_name"`) || !strings.Contains(f.filters[0], `"operation":"EQUALS"`) {
		t.Errorf("filter %s", f.filters[0])
	}
	other := owner
	other.UID = "uid-2"
	if _, found, err := r.FindByOwner(context.Background(), other); err != nil || found {
		t.Errorf("an owner recreated under the same name adopted its predecessor's run: %v %v", found, err)
	}
}

func TestStatus(t *testing.T) {
	f := &fakeKFP{runs: map[string]map[string]any{
		"ok": {"state": "SUCCEEDED"}, "bad": {"state": "FAILED", "error": map[string]any{"message": "oom"}},
		"stop": {"state": "CANCELED"}, "skip": {"state": "SKIPPED"}, "run": {"state": "RUNNING"},
		"new": {"state": "PENDING"}, "blank": {}, "odd": {"state": "SOMETHING_NEW"},
	}}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	r := &Runner{Endpoint: srv.URL}
	for id, want := range map[string]pipelinerunner.Phase{
		"ok": pipelinerunner.PhaseSucceeded, "bad": pipelinerunner.PhaseFailed, "stop": pipelinerunner.PhaseFailed,
		"skip": pipelinerunner.PhaseFailed, "run": pipelinerunner.PhaseRunning, "new": pipelinerunner.PhasePending,
		"blank": pipelinerunner.PhasePending, "odd": pipelinerunner.PhasePending,
	} {
		got, msg, err := r.Status(context.Background(), pipelinerunner.RunRef{Name: id})
		if err != nil || got != want {
			t.Errorf("%s: %s %v, want %s", id, got, err, want)
		}
		if id == "bad" && msg != "oom" {
			t.Errorf("message %q", msg)
		}
	}
}

func TestCancel(t *testing.T) {
	f := &fakeKFP{runs: map[string]map[string]any{"r1": {"state": "RUNNING"}}}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	r := &Runner{Endpoint: srv.URL}
	if err := r.Cancel(context.Background(), pipelinerunner.RunRef{Name: "r1"}); err != nil || len(f.killed) != 1 {
		t.Errorf("cancel: %v %v", err, f.killed)
	}
	if err := r.Cancel(context.Background(), pipelinerunner.RunRef{Name: "gone"}); err != nil {
		t.Errorf("a gone run is not an error: %v", err)
	}
	if err := r.Healthy(context.Background()); err != nil {
		t.Errorf("healthz: %v", err)
	}
}

func TestDisplayName_LongOwnerIsHashed(t *testing.T) {
	long := pipelinerunner.OwnerRef{Kind: "ModelBuild", Namespace: strings.Repeat("n", 63), Name: strings.Repeat("b", 100), UID: "u"}
	got := DisplayName(long)
	if len(got) > maxDisplayName || got != DisplayName(long) || !strings.HasPrefix(got, "agentidp/modelbuild/") {
		t.Errorf("%q (%d)", got, len(got))
	}
}
