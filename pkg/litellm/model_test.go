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

package litellm

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
)

// fakeModelRouter is LiteLLM's model-management API as verified live against v1.97.0: the
// 400-with-"not found" answers for an unknown id, the {"data":[...]} info shape, and
// model_info.id as the identity for new/update/delete.
type fakeModelRouter struct {
	models map[string]modelRequest
	calls  []string
}

func (f *fakeModelRouter) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/model/info", func(w http.ResponseWriter, r *http.Request) {
		f.calls = append(f.calls, "info")
		id := r.URL.Query().Get("litellm_model_id")
		m, ok := f.models[id]
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"detail":{"error":"Model id = ` + id + ` not found on litellm proxy"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{
			"model_name": m.ModelName, "litellm_params": m.Params, "model_info": m.Info}}})
	})
	mux.HandleFunc("/model/new", func(w http.ResponseWriter, r *http.Request) {
		f.calls = append(f.calls, "new")
		var req modelRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.models[req.Info["id"].(string)] = req
		_, _ = w.Write([]byte(`{"model_id":"` + req.Info["id"].(string) + `"}`))
	})
	mux.HandleFunc("/model/update", func(w http.ResponseWriter, r *http.Request) {
		f.calls = append(f.calls, "update")
		var req modelRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		id := req.Info["id"].(string)
		m := f.models[id]
		m.Params = req.Params
		f.models[id] = m
		_, _ = w.Write([]byte(`{"model_id":"` + id + `"}`))
	})
	mux.HandleFunc("/model/delete", func(w http.ResponseWriter, r *http.Request) {
		f.calls = append(f.calls, "delete")
		var req struct {
			ID string `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if _, ok := f.models[req.ID]; !ok {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"{'error': 'Model with id=` + req.ID + ` not found in db'}","code":"400"}}`))
			return
		}
		delete(f.models, req.ID)
		_, _ = w.Write([]byte(`{"message":"deleted"}`))
	})
	return mux
}

func TestEnsureModelCreatesUpdatesAndSettles(t *testing.T) {
	f := &fakeModelRouter{models: map[string]modelRequest{}}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	c := NewClient(srv.URL, "sk-master", nil)
	ctx := context.Background()

	spec := ModelSpec{Name: PoolModelName("ns", "pool"), ID: PoolModelName("ns", "pool"),
		UpstreamModel: "openai/qwen-0.5b", APIBase: "http://pool-standalone.ns.svc:11434/v1", APIKey: "none",
		Info: map[string]string{"agentidp_pool": "ns/pool"}}
	if err := c.EnsureModel(ctx, spec); err != nil {
		t.Fatalf("first ensure: %v", err)
	}
	if got := f.models["pool-ns-pool"]; got.ModelName != "pool-ns-pool" || got.Params.APIBase != spec.APIBase || got.Info["agentidp_pool"] != "ns/pool" {
		t.Fatalf("registered model = %+v", got)
	}
	// Same spec again: a read, no write.
	f.calls = nil
	if err := c.EnsureModel(ctx, spec); err != nil {
		t.Fatalf("second ensure: %v", err)
	}
	if len(f.calls) != 1 || f.calls[0] != "info" {
		t.Fatalf("unchanged spec should only read; calls = %v", f.calls)
	}
	// Moved endpoint: an in-place update, not a new deployment.
	spec.APIBase = "http://elsewhere.ns.svc:8000/v1"
	f.calls = nil
	if err := c.EnsureModel(ctx, spec); err != nil {
		t.Fatalf("third ensure: %v", err)
	}
	if len(f.calls) != 2 || f.calls[1] != "update" {
		t.Fatalf("moved endpoint should update; calls = %v", f.calls)
	}
	if got := f.models["pool-ns-pool"].Params.APIBase; got != spec.APIBase {
		t.Fatalf("api_base after update = %q", got)
	}
	m, err := c.GetModel(ctx, spec.ID)
	if err != nil || m.APIBase != spec.APIBase || m.UpstreamModel != "openai/qwen-0.5b" {
		t.Fatalf("GetModel = %+v, %v", m, err)
	}
}

func TestDeleteModelIsIdempotent(t *testing.T) {
	f := &fakeModelRouter{models: map[string]modelRequest{"pool-ns-pool": {ModelName: "pool-ns-pool", Info: map[string]any{"id": "pool-ns-pool"}}}}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	c := NewClient(srv.URL, "sk-master", nil)
	ctx := context.Background()

	if err := c.DeleteModel(ctx, "pool-ns-pool"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := c.DeleteModel(ctx, "pool-ns-pool"); err != nil {
		t.Fatalf("second delete must be success, got %v", err)
	}
	_, err := c.GetModel(ctx, "pool-ns-pool")
	if !IsModelNotFound(err) {
		t.Fatalf("GetModel after delete = %v, want not-found", err)
	}
}

func TestModelPrices(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/model/info" || r.URL.RawQuery != "" {
			t.Errorf("asked %s", r.URL)
		}
		_, _ = w.Write([]byte(`{"data":[
			{"model_name":"gpt-small","model_info":{"id":"1"}},
			{"model_name":"gpt-small","model_info":{"id":"2","input_cost_per_token":1.5e-07,"output_cost_per_token":6e-07}},
			{"model_name":"gpt-small","model_info":{"id":"3","input_cost_per_token":9,"output_cost_per_token":9}},
			{"model_name":"half","model_info":{"id":"4","input_cost_per_token":1e-07,"output_cost_per_token":null}},
			{"model_name":"pool-a-b","model_info":{"id":"pool-a-b","input_cost_per_token":0,"output_cost_per_token":0}}]}`))
	}))
	defer srv.Close()
	got, err := NewClient(srv.URL, "sk-master", nil).ModelPrices(context.Background())
	// A model priced at nothing is one LiteLLM knows no price for.
	want := map[string]ModelPrice{"gpt-small": {InputPerToken: 1.5e-07, OutputPerToken: 6e-07}}
	if err != nil || !maps.Equal(got, want) {
		t.Errorf("got %v, %v, want %v", got, err, want)
	}
}
