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

// Package promq asks Prometheus how busy pods are. Each signal is one instant query for the whole
// cluster, answered by "namespace/pod". A pod nothing was measured for is absent, never zero.
package promq

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/prometheus/client_golang/api"
	promv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"
)

// The labels a series names its pod with. dcgm-exporter names the pod that holds the GPU, and a
// ServiceMonitor renames those labels to exported_* to keep them apart from the exporter's own.
const (
	byPod    = "by (namespace, pod)"
	byGPUPod = "by (namespace, pod, exported_namespace, exported_pod)"
)

// usage selects the pod's own cgroup, not its containers': gVisor runs containers outside theirs,
// which then read zero. The pause container matches too, and is never above its pod.
const usage = `{container="",pod!=""}`

// What an engine calls its finished requests, its queue, and a series that is there for as long as it
// runs: vLLM, the same inside Ray (where the ":" is a "_"), and SGLang. Ray publishes a gauge once for
// each time it is set, so an engine there has a queue only while it works, and its counter only from its
// first request: the count of its replica's starts, Ray Serve's own, says that it runs. Read from the
// engines' own /metrics on 2026-12-22.
const (
	finished = `{__name__=~"(ray_)?vllm[:_]request_success_total|sglang:num_requests_total"}`
	waiting  = `{__name__=~"(ray_)?vllm[:_]num_requests_waiting|sglang:num_queue_reqs"}`
	alive    = `vllm:num_requests_waiting|sglang:num_queue_reqs|ray_serve_deployment_replica_starts_total`

	// zero is 0 for each engine that runs.
	zero = ` or 0 * max ` + byPod + ` ({__name__=~"` + alive + `"})`
)

// Client asks one Prometheus.
type Client struct{ api promv1.API }

// New is a client of the Prometheus at address.
func New(address string) (*Client, error) {
	c, err := api.NewClient(api.Config{Address: address})
	if err != nil {
		return nil, fmt.Errorf("prometheus address %q: %w", address, err)
	}
	return &Client{api: promv1.NewAPI(c)}, nil
}

// Requests is how many requests each engine completed. A counter can be born with the first request,
// so what one born in the window started at counts too, and a live engine without one had none.
func (c *Client) Requests(ctx context.Context, window time.Duration) (map[string]float64, error) {
	return c.query(ctx, `sum `+byPod+` ((increase(`+finished+`[%[1]s]) + (min_over_time(`+finished+`[%[1]s]) unless `+
		finished+` offset %[1]s)) or increase(`+finished+`[%[1]s]) or 0 * last_over_time({__name__=~"`+alive+`"}[%[1]s]))`, window)
}

// PeakConcurrent is the most requests each engine ran and queued at once.
func (c *Client) PeakConcurrent(ctx context.Context, window time.Duration) (map[string]float64, error) {
	return c.query(ctx, `max_over_time((sum `+byPod+
		` ({__name__=~"(ray_)?vllm[:_]num_requests_(waiting|running)|sglang:num_(queue|running)_reqs"})`+zero+`)[%s:1m])`, window)
}

// WaitingFraction is the share of the window each engine had requests queued, 0 to 1.
func (c *Client) WaitingFraction(ctx context.Context, window time.Duration) (map[string]float64, error) {
	return c.query(ctx, `avg_over_time((sum `+byPod+
		` (`+waiting+`) > bool 0`+zero+`)[%s:1m])`, window)
}

// GPUUtil is how busy each pod's GPUs were on average, 0 to 1. dcgm-exporter 4.9 (GPU Operator 26.7)
// says it as a ratio, and memory in bytes, under new names; older ones in percent and MiB.
func (c *Client) GPUUtil(ctx context.Context, window time.Duration) (map[string]float64, error) {
	return c.query(ctx, `avg `+byGPUPod+` (avg_over_time(DCGM_FI_DEV_GPU_UTIL_RATIO[%[1]s]) or avg_over_time(DCGM_FI_DEV_GPU_UTIL[%[1]s]) / 100)`, window)
}

// GPUMemPeakFraction is the largest share of its card's memory any of a pod's GPUs used, 0 to 1.
func (c *Client) GPUMemPeakFraction(ctx context.Context, window time.Duration) (map[string]float64, error) {
	return c.query(ctx, `max `+byGPUPod+
		` (max_over_time((DCGM_FI_DEV_FB_USED_BYTES / (DCGM_FI_DEV_FB_USED_BYTES + DCGM_FI_DEV_FB_FREE_BYTES)`+
		` or DCGM_FI_DEV_FB_USED / (DCGM_FI_DEV_FB_USED + DCGM_FI_DEV_FB_FREE))[%s:1m]))`, window)
}

// CPUP95 is the 95th percentile of the cores each pod used.
func (c *Client) CPUP95(ctx context.Context, window time.Duration) (map[string]float64, error) {
	return c.query(ctx, `quantile_over_time(0.95, max `+byPod+` (rate(container_cpu_usage_seconds_total`+usage+`[5m]))[%s:5m])`, window)
}

// MemPeak is the most memory each pod used, in bytes.
func (c *Client) MemPeak(ctx context.Context, window time.Duration) (map[string]float64, error) {
	return c.query(ctx, `max_over_time(max `+byPod+` (container_memory_working_set_bytes`+usage+`)[%s:5m])`, window)
}

// Seen is how many seconds back each pod's engine and GPU series reach, at most the window. A pool
// can have run for weeks before Prometheus was let in: nothing seen since then is not idleness.
func (c *Client) Seen(ctx context.Context, window time.Duration) (map[string]float64, error) {
	return c.query(ctx, `time() - min `+byGPUPod+
		` (min_over_time(timestamp({__name__=~"`+alive+`|DCGM_FI_DEV_GPU_UTIL(_RATIO)?"})[%s:1m]))`, window)
}

// query asks expr over window, which stands at its %s.
func (c *Client) query(ctx context.Context, expr string, window time.Duration) (map[string]float64, error) {
	value, _, err := c.api.Query(ctx, fmt.Sprintf(expr, model.Duration(window)), time.Now())
	if err != nil {
		return nil, fmt.Errorf("asking Prometheus: %w", err)
	}
	samples, ok := value.(model.Vector)
	if !ok {
		return nil, fmt.Errorf("asking Prometheus: got a %s, want a vector", value.Type())
	}
	out := make(map[string]float64, len(samples))
	for _, s := range samples {
		namespace, pod := s.Metric["exported_namespace"], s.Metric["exported_pod"]
		if pod == "" {
			namespace, pod = s.Metric["namespace"], s.Metric["pod"]
		}
		v, key := float64(s.Value), string(namespace)+"/"+string(pod)
		if pod == "" || math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		// Only Seen has two rows for a pod, its engine's and its GPU's: the shorter counts.
		if other, ok := out[key]; !ok || v < other {
			out[key] = v
		}
	}
	return out, nil
}
