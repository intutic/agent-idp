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
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// PoolModelName is the LiteLLM model_name (and model_info.id) a ModelPool registers as: one
// deployment per pool, never load-balanced with another pool that happens to serve the same
// base model, and addressable by an agent that only knows the pool's namespace and name.
func PoolModelName(namespace, pool string) string { return fmt.Sprintf("pool-%s-%s", namespace, pool) }

// PoolObjectiveModelName is the router model name of one of a pool's request objectives: the
// pool's own, with every request tagged with the objective.
func PoolObjectiveModelName(namespace, pool, objective string) string {
	return PoolModelName(namespace, pool) + "-" + objective
}

// PoolAdapterModelName is the router model of a pool's LoRA adapter, namespaced like the pool's
// own so two tenants' adapters of one name never share a route.
func PoolAdapterModelName(namespace, pool, adapter string) string {
	return fmt.Sprintf("pool-%s-%s-lora-%s", namespace, pool, adapter)
}

// ModelSpec is one model-router deployment: a public name agents request, routed to an
// OpenAI-compatible upstream. Shapes verified against LiteLLM v1.97.0 (kind, 2026-09-25):
// POST /model/new honours a client-chosen model_info.id, GET /model/info?litellm_model_id=<id>
// returns {"data":[{model_name, litellm_params, model_info}]} for a known id and HTTP 400
// ("not found on litellm proxy") for an unknown one, POST /model/update takes model_info.id
// plus the litellm_params to replace, and POST /model/delete {"id"} answers 400 ("not found
// in db") once the model is gone.
type ModelSpec struct {
	// Name is the model_name clients request; ID is the deterministic model_info.id used for
	// idempotent create/update/delete. The operator uses PoolModelName for both.
	Name, ID string
	// UpstreamModel is litellm_params.model: LiteLLM's provider-prefixed upstream model name
	// ("openai/<served model name>" for any OpenAI-compatible server).
	UpstreamModel string
	// APIBase is the upstream's OpenAI-compatible base URL; APIKey the credential it wants
	// (self-hosted engines take any non-empty value).
	APIBase, APIKey string
	// Info is stamped into model_info for operators reading LiteLLM's own UI/API.
	Info map[string]string
	// ExtraHeaders are sent with every upstream request (litellm_params.extra_headers).
	ExtraHeaders map[string]string
}

// Model is a registered model as LiteLLM reports it.
type Model struct {
	Name          string
	ID            string
	UpstreamModel string
	APIBase       string
}

type modelParams struct {
	Model        string            `json:"model"`
	APIBase      string            `json:"api_base,omitempty"`
	APIKey       string            `json:"api_key,omitempty"`
	ExtraHeaders map[string]string `json:"extra_headers,omitempty"`
}

type modelRequest struct {
	ModelName string         `json:"model_name,omitempty"`
	Params    modelParams    `json:"litellm_params"`
	Info      map[string]any `json:"model_info"`
}

type modelInfoResponse struct {
	Data []struct {
		ModelName string `json:"model_name"`
		// Only what Model reports: LiteLLM echoes other params (extra_headers among them) in
		// shapes of its own choosing.
		Params struct {
			Model   string `json:"model"`
			APIBase string `json:"api_base"`
		} `json:"litellm_params"`
		Info struct {
			ID string `json:"id"`
		} `json:"model_info"`
	} `json:"data"`
}

// IsModelNotFound reports whether err is LiteLLM's answer for an unknown model id — a 400
// whose body says "not found", on both /model/info and /model/delete.
func IsModelNotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest &&
		strings.Contains(apiErr.Body, "not found")
}

// GetModel fetches the model registered under id. Returns an error satisfying
// IsModelNotFound when there is none.
func (c *Client) GetModel(ctx context.Context, id string) (Model, error) {
	var resp modelInfoResponse
	if err := c.do(ctx, "GET", "/model/info?litellm_model_id="+url.QueryEscape(id), nil, &resp); err != nil {
		return Model{}, err
	}
	if len(resp.Data) == 0 {
		return Model{}, &APIError{StatusCode: http.StatusBadRequest, Body: "model " + id + " not found (empty data)"}
	}
	d := resp.Data[0]
	return Model{Name: d.ModelName, ID: d.Info.ID, UpstreamModel: d.Params.Model, APIBase: d.Params.APIBase}, nil
}

// ModelPrice is what a model costs, in USD per token.
type ModelPrice struct{ InputPerToken, OutputPerToken float64 }

// ModelPrices is the price of every registered model LiteLLM knows one for, by model_name: from its
// own price list, or the deployment's settings. Of several deployments the first priced one counts.
func (c *Client) ModelPrices(ctx context.Context) (map[string]ModelPrice, error) {
	var resp struct {
		Data []struct {
			ModelName string `json:"model_name"`
			Info      struct {
				Input  float64 `json:"input_cost_per_token"`
				Output float64 `json:"output_cost_per_token"`
			} `json:"model_info"`
		} `json:"data"`
	}
	if err := c.do(ctx, "GET", "/model/info", nil, &resp); err != nil {
		return nil, fmt.Errorf("listing model prices: %w", err)
	}
	prices := map[string]ModelPrice{}
	for _, d := range resp.Data {
		if _, ok := prices[d.ModelName]; !ok && d.Info.Input > 0 && d.Info.Output > 0 {
			prices[d.ModelName] = ModelPrice{InputPerToken: d.Info.Input, OutputPerToken: d.Info.Output}
		}
	}
	return prices, nil
}

// EnsureModel converges the router's deployment for spec.ID: creates it when absent, updates
// its upstream in place when the model or base URL moved, and leaves it alone otherwise.
// Idempotent and safe on every reconcile.
func (c *Client) EnsureModel(ctx context.Context, spec ModelSpec) error {
	info := map[string]any{"id": spec.ID}
	for k, v := range spec.Info {
		info[k] = v
	}
	req := modelRequest{
		ModelName: spec.Name,
		Params:    modelParams{Model: spec.UpstreamModel, APIBase: spec.APIBase, APIKey: spec.APIKey, ExtraHeaders: spec.ExtraHeaders},
		Info:      info,
	}
	existing, err := c.GetModel(ctx, spec.ID)
	switch {
	case IsModelNotFound(err):
		if err := c.do(ctx, "POST", "/model/new", req, nil); err != nil {
			return fmt.Errorf("registering model %q: %w", spec.Name, err)
		}
		return nil
	case err != nil:
		return fmt.Errorf("checking model %q: %w", spec.Name, err)
	}
	if existing.UpstreamModel == spec.UpstreamModel && existing.APIBase == spec.APIBase {
		return nil
	}
	// /model/update identifies the deployment by model_info.id; model_name is not updatable
	// there and is unchanged anyway.
	req.ModelName = ""
	if err := c.do(ctx, "POST", "/model/update", req, nil); err != nil {
		return fmt.Errorf("updating model %q: %w", spec.Name, err)
	}
	return nil
}

// DeleteModel removes the deployment registered under id. Idempotent: an already-absent id
// is success, since Teardown must tolerate being called repeatedly.
func (c *Client) DeleteModel(ctx context.Context, id string) error {
	req := struct {
		ID string `json:"id"`
	}{ID: id}
	if err := c.do(ctx, "POST", "/model/delete", req, nil); err != nil && !IsModelNotFound(err) {
		return err
	}
	return nil
}
