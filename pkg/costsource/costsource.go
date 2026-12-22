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

// Package costsource reads what pods cost from OpenCost or Kubecost, which serve the same API.
package costsource

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/intutic/agent-idp/pkg/efficiency"
)

// shortcut: a pod's row is about 2 KB, so 16 MiB is about 7,000 pods seen in one window; ask for
// fewer rows when a cluster runs more.
const maxBody = 16 << 20

// prefixes is where each provider serves the allocation API.
var prefixes = map[string]string{"opencost": "", "kubecost": "/model"}

// Client asks one cost source.
type Client struct{ provider, endpoint string }

// New is a client of provider (opencost or kubecost) at address, an http or https URL.
func New(provider, address string) (*Client, error) {
	prefix, ok := prefixes[provider]
	if !ok {
		return nil, fmt.Errorf("cost provider %q is neither opencost nor kubecost", provider)
	}
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("cost address %q is not an http or https URL", address)
	}
	return &Client{provider: provider, endpoint: strings.TrimSuffix(address, "/") + prefix + "/allocation"}, nil
}

// PodCosts is what each pod cost over window, in USD per hour of the window, by "namespace/pod". A
// pod priced at nothing is left out: it requests nothing and the source saw no usage of it (one
// under gVisor, say), which does not make it free.
func (c *Client) PodCosts(ctx context.Context, window time.Duration) (map[string]efficiency.Cost, error) {
	rows, hours, err := c.allocations(ctx, window, url.Values{"aggregate": {"namespace,pod"}})
	if err != nil {
		return nil, err
	}
	costs := make(map[string]efficiency.Cost, len(rows))
	for pod, r := range rows {
		if r.CPU == 0 && r.RAM == 0 && r.GPU == 0 && r.Total == 0 {
			continue
		}
		costs[pod] = efficiency.Cost{
			CPU: efficiency.Known(r.CPU / hours), RAM: efficiency.Known(r.RAM / hours),
			GPU: efficiency.Known(r.GPU / hours), Total: efficiency.Known(r.Total / hours),
		}
	}
	return costs, nil
}

// IdleGPUCost is what the cluster's GPUs that nothing requested cost over window, in USD per hour,
// unknown when the source reports no idle cost.
func (c *Client) IdleGPUCost(ctx context.Context, window time.Duration) (efficiency.Sample, error) {
	rows, hours, err := c.allocations(ctx, window, url.Values{"aggregate": {"cluster"}, "includeIdle": {"true"}})
	if err != nil {
		return efficiency.Sample{}, err
	}
	idle, ok := rows["__idle__"]
	if !ok {
		return efficiency.Sample{}, nil
	}
	return efficiency.Known(idle.GPU / hours), nil
}

type allocation struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	CPU   float64   `json:"cpuCost"`
	RAM   float64   `json:"ramCost"`
	GPU   float64   `json:"gpuCost"`
	Total float64   `json:"totalCost"`
}

// allocations are the rows q asks for over window, and the hours they cover.
func (c *Client) allocations(ctx context.Context, window time.Duration, q url.Values) (map[string]allocation, float64, error) {
	// The API takes whole units, and rounds a window in hours out to the end of the hour.
	minutes := int64((window + time.Minute - 1) / time.Minute)
	q.Set("window", fmt.Sprintf("%dm", minutes))
	q.Set("accumulate", "true")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint+"?"+q.Encode(), nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("asking the cost source: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("the cost source answered %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, 0, fmt.Errorf("reading the cost source's answer: %w", err)
	}
	if len(body) > maxBody {
		return nil, 0, fmt.Errorf("the cost source's answer is over %d bytes", maxBody)
	}
	var answer struct {
		Data []map[string]allocation `json:"data"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return nil, 0, fmt.Errorf("decoding the cost source's answer: %w", err)
	}
	if answer.Data == nil {
		return nil, 0, fmt.Errorf("the cost source's answer has no data")
	}
	// Accumulated, the window is one set of rows, or none when nothing ran.
	if len(answer.Data) == 0 {
		return nil, 1, nil
	}
	rows, hours := answer.Data[0], float64(minutes)/60
	// Kubecost gives every whole hour (or day) the window touches, less the last hour or two it has
	// not read yet, so its rows say what they cover.
	if c.provider == "kubecost" {
		if covered := cover(rows).Hours(); covered > 0 {
			hours = covered
		}
	}
	return rows, hours, nil
}

// cover is the time from the first row's start to the last row's end, 0 when no row says.
func cover(rows map[string]allocation) time.Duration {
	var start, end time.Time
	for _, r := range rows {
		if !r.Start.IsZero() && (start.IsZero() || r.Start.Before(start)) {
			start = r.Start
		}
		if r.End.After(end) {
			end = r.End
		}
	}
	if start.IsZero() {
		return 0
	}
	return end.Sub(start)
}
