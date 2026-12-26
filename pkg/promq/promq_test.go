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

package promq

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// serve is a Prometheus that answers every query with result, and records the queries.
func serve(t *testing.T, result string) (*Client, *[]string) {
	t.Helper()
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/query" {
			t.Errorf("asked %s, want an instant query", r.URL.Path)
		}
		asked = append(asked, r.FormValue("query"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(result))
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return c, &asked
}

func vector(samples string) string {
	return `{"status":"success","data":{"resultType":"vector","result":[` + samples + `]}}`
}

func TestSignals(t *testing.T) {
	type signal = func(*Client, context.Context, time.Duration) (map[string]float64, error)
	for name, tc := range map[string]struct {
		signal signal
		query  string
	}{
		"Requests": {(*Client).Requests, `sum by (namespace, pod) (` +
			`(increase({__name__=~"(ray_)?vllm[:_]request_success_total|sglang:num_requests_total"}[1d])` +
			` + (min_over_time({__name__=~"(ray_)?vllm[:_]request_success_total|sglang:num_requests_total"}[1d])` +
			` unless {__name__=~"(ray_)?vllm[:_]request_success_total|sglang:num_requests_total"} offset 1d))` +
			` or increase({__name__=~"(ray_)?vllm[:_]request_success_total|sglang:num_requests_total"}[1d])` +
			` or 0 * last_over_time({__name__=~"vllm:num_requests_waiting|sglang:num_queue_reqs|ray_serve_deployment_replica_starts_total"}[1d]))`},
		"PromptTokens": {(*Client).PromptTokens, `sum by (namespace, pod) (` +
			`(increase({__name__=~"((ray_)?vllm[:_]|sglang:)prompt_tokens_total"}[1d])` +
			` + (min_over_time({__name__=~"((ray_)?vllm[:_]|sglang:)prompt_tokens_total"}[1d])` +
			` unless {__name__=~"((ray_)?vllm[:_]|sglang:)prompt_tokens_total"} offset 1d))` +
			` or increase({__name__=~"((ray_)?vllm[:_]|sglang:)prompt_tokens_total"}[1d])` +
			` or 0 * last_over_time({__name__=~"vllm:num_requests_waiting|sglang:num_queue_reqs|ray_serve_deployment_replica_starts_total"}[1d]))`},
		"OutputTokens": {(*Client).OutputTokens, `sum by (namespace, pod) (` +
			`(increase({__name__=~"((ray_)?vllm[:_]|sglang:)generation_tokens_total"}[1d])` +
			` + (min_over_time({__name__=~"((ray_)?vllm[:_]|sglang:)generation_tokens_total"}[1d])` +
			` unless {__name__=~"((ray_)?vllm[:_]|sglang:)generation_tokens_total"} offset 1d))` +
			` or increase({__name__=~"((ray_)?vllm[:_]|sglang:)generation_tokens_total"}[1d])` +
			` or 0 * last_over_time({__name__=~"vllm:num_requests_waiting|sglang:num_queue_reqs|ray_serve_deployment_replica_starts_total"}[1d]))`},
		"ClaimPeak": {(*Client).ClaimPeak,
			`max_over_time((sum by (namespace, exported_namespace, warmpool_name) (` +
				`(increase(agent_sandbox_claim_creation_total[5m])` +
				` + (min_over_time(agent_sandbox_claim_creation_total[5m]) unless agent_sandbox_claim_creation_total offset 5m))` +
				` or increase(agent_sandbox_claim_creation_total[5m])))[1d:5m])`},
		"ColdShare": {(*Client).ColdShare,
			`sum by (namespace, exported_namespace, warmpool_name) (increase(agent_sandbox_claim_creation_total{launch_type="cold"}[1d]))` +
				` / sum by (namespace, exported_namespace, warmpool_name) (increase(agent_sandbox_claim_creation_total[1d]))`},
		"PeakConcurrent": {(*Client).PeakConcurrent,
			`max_over_time((sum by (namespace, pod) ({__name__=~"(ray_)?vllm[:_]num_requests_(waiting|running)|sglang:num_(queue|running)_reqs"})` +
				` or 0 * max by (namespace, pod) ({__name__=~"vllm:num_requests_waiting|sglang:num_queue_reqs|ray_serve_deployment_replica_starts_total"}))[1d:1m])`},
		"WaitingFraction": {(*Client).WaitingFraction,
			`avg_over_time((sum by (namespace, pod) ({__name__=~"(ray_)?vllm[:_]num_requests_waiting|sglang:num_queue_reqs"}) > bool 0` +
				` or 0 * max by (namespace, pod) ({__name__=~"vllm:num_requests_waiting|sglang:num_queue_reqs|ray_serve_deployment_replica_starts_total"}))[1d:1m])`},
		"GPUUtil": {(*Client).GPUUtil,
			`avg by (namespace, pod, exported_namespace, exported_pod) (` +
				`avg_over_time(DCGM_FI_DEV_GPU_UTIL_RATIO[1d]) unless max_over_time(DCGM_FI_DEV_FB_USED_BYTES{vgpu!=""}[1d]) == 0` +
				` or avg_over_time(DCGM_FI_DEV_GPU_UTIL[1d]) / 100 unless max_over_time(DCGM_FI_DEV_FB_USED{vgpu!=""}[1d]) == 0)`},
		"GPUMemPeakFraction": {(*Client).GPUMemPeakFraction,
			`max by (namespace, pod, exported_namespace, exported_pod) (` +
				`max_over_time((DCGM_FI_DEV_FB_USED_BYTES / (DCGM_FI_DEV_FB_USED_BYTES + DCGM_FI_DEV_FB_FREE_BYTES)` +
				` or DCGM_FI_DEV_FB_USED / (DCGM_FI_DEV_FB_USED + DCGM_FI_DEV_FB_FREE))[1d:1m]))`},
		"CPUP95": {(*Client).CPUP95,
			`quantile_over_time(0.95, max by (namespace, pod) (rate(container_cpu_usage_seconds_total{container="",pod!=""}[5m]))[1d:5m])`},
		"MemPeak": {(*Client).MemPeak,
			`max_over_time(max by (namespace, pod) (container_memory_working_set_bytes{container="",pod!=""})[1d:5m])`},
		"Seen": {(*Client).Seen,
			`time() - min by (namespace, pod, exported_namespace, exported_pod) (min_over_time(timestamp(` +
				`{__name__=~"vllm:num_requests_waiting|sglang:num_queue_reqs|ray_serve_deployment_replica_starts_total|DCGM_FI_DEV_GPU_UTIL(_RATIO)?"})[1d:1m]))`},
	} {
		t.Run(name, func(t *testing.T) {
			c, asked := serve(t, vector(`{"metric":{"namespace":"a","pod":"b"},"value":[1766387700,"0"]},`+
				`{"metric":{"namespace":"a","pod":"c"},"value":[1766387700,"2.5"]}`))
			got, err := tc.signal(c, context.Background(), 24*time.Hour)
			if err != nil || !maps.Equal(got, map[string]float64{"a/b": 0, "a/c": 2.5}) {
				t.Errorf("got %v, %v", got, err)
			}
			if len(*asked) != 1 || (*asked)[0] != tc.query {
				t.Errorf("asked %q\nwant one %q", *asked, tc.query)
			}
		})
	}
}

func TestAnswers(t *testing.T) {
	for _, tc := range []struct {
		name, result string
		want         map[string]float64
		ok           bool
	}{
		{"an engine and its GPU, the shorter history", vector(`{"metric":{"namespace":"a","pod":"b"},"value":[1766387700,"9000"]},` +
			`{"metric":{"namespace":"gpu","pod":"dcgm","exported_namespace":"a","exported_pod":"b"},"value":[1766387700,"60"]},` +
			`{"metric":{"namespace":"a","pod":"c"},"value":[1766387700,"60"]},` +
			`{"metric":{"namespace":"gpu","pod":"dcgm","exported_namespace":"a","exported_pod":"c"},"value":[1766387700,"9000"]}`),
			map[string]float64{"a/b": 60, "a/c": 60}, true},
		{"nothing measured", vector(``), map[string]float64{}, true},
		// dcgm-exporter behind a ServiceMonitor: namespace and pod are the exporter's own.
		{"a GPU's pod behind the exporter's",
			vector(`{"metric":{"namespace":"gpu-operator","pod":"dcgm-x","exported_namespace":"a","exported_pod":"b"},"value":[1766387700,"0.5"]}`),
			map[string]float64{"a/b": 0.5}, true},
		{"a warm pool behind the controller's namespace",
			vector(`{"metric":{"namespace":"agent-sandbox-system","exported_namespace":"a","warmpool_name":"b"},"value":[1766387700,"3"]}`),
			map[string]float64{"a/b": 3}, true},
		{"a warm pool scraped with honored labels",
			vector(`{"metric":{"namespace":"a","warmpool_name":"b"},"value":[1766387700,"3"]}`), map[string]float64{"a/b": 3}, true},
		{"a GPU no pod holds", vector(`{"metric":{},"value":[1766387700,"0"]}`), map[string]float64{}, true},
		{"a division by zero", vector(`{"metric":{"namespace":"a","pod":"b"},"value":[1766387700,"NaN"]}`), map[string]float64{}, true},
		{"not a vector", `{"status":"success","data":{"resultType":"scalar","result":[1766387700,"1"]}}`, nil, false},
		{"an error", `{"status":"error","errorType":"bad_data","error":"no"}`, nil, false},
		{"not JSON", `<html>`, nil, false},
	} {
		c, _ := serve(t, tc.result)
		if got, err := c.Requests(context.Background(), time.Hour); (err == nil) != tc.ok || !maps.Equal(got, tc.want) {
			t.Errorf("%s: got %v, %v, want %v, ok %v", tc.name, got, err, tc.want, tc.ok)
		}
	}
}

func TestWindows(t *testing.T) {
	for window, want := range map[time.Duration]string{168 * time.Hour: "[1w]", 90 * time.Minute: "[1h30m]", 2 * time.Minute: "[2m]"} {
		c, asked := serve(t, vector(``))
		if _, err := c.Requests(context.Background(), window); err != nil || !strings.Contains((*asked)[0], want) {
			t.Errorf("%s: asked %q, %v, want %s", window, *asked, err, want)
		}
	}
}

func TestCancelled(t *testing.T) {
	c, _ := serve(t, vector(``))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Requests(ctx, time.Hour); err == nil {
		t.Error("a cancelled query gave no error")
	}
}
