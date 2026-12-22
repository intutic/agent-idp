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

package costsource

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/intutic/agent-idp/pkg/efficiency"
)

// serve answers every request with status and body, and records what was asked.
func serve(t *testing.T, provider string, status int, body string) (*Client, *[]string) {
	t.Helper()
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.URL.String())
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	c, err := New(provider, srv.URL+"/")
	if err != nil {
		t.Fatal(err)
	}
	return c, &asked
}

// recorded is a response of OpenCost 1.122.0 on the kind lane, cut to a few rows and fields.
func recorded(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func near(s efficiency.Sample, want float64) bool { return s.Known && math.Abs(s.Value-want) < 1e-9 }

func TestNew(t *testing.T) {
	for _, tc := range []struct {
		provider, address string
		ok                bool
	}{
		{"opencost", "http://opencost.opencost.svc:9003", true},
		{"kubecost", "https://kubecost.example.com", true},
		{"", "http://opencost.opencost.svc:9003", false},
		{"OpenCost", "http://opencost.opencost.svc:9003", false},
		{"opencost", "", false},
		{"opencost", "opencost.opencost.svc:9003", false},
		{"opencost", "file:///etc/passwd", false},
	} {
		if _, err := New(tc.provider, tc.address); (err == nil) != tc.ok {
			t.Errorf("New(%q, %q) = %v, want ok %v", tc.provider, tc.address, err, tc.ok)
		}
	}
}

func TestPodCosts(t *testing.T) {
	for provider, path := range map[string]string{"opencost": "/allocation", "kubecost": "/model/allocation"} {
		c, asked := serve(t, provider, http.StatusOK, recorded(t, "pods.json"))
		got, err := c.PodCosts(context.Background(), 10*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if want := "GET " + path + "?accumulate=true&aggregate=namespace%2Cpod&window=10m"; len(*asked) != 1 || (*asked)[0] != want {
			t.Errorf("%s was asked %q, want one %q", provider, *asked, want)
		}
		// The recorded row holds ten minutes' cost: an hour's is six times that.
		if a := got["effr-lab/pool-a"]; len(got) != 2 || !near(a.CPU, 0.0008*6) || !near(a.RAM, 0.0002*6) || !near(a.GPU, 0) || !near(a.Total, 0.001*6) {
			t.Errorf("%s: got %+v", provider, got)
		}
	}
}

func TestPodCostsWindows(t *testing.T) {
	const row = `{"code":200,"data":[{"a/b":{"cpuCost":0,"ramCost":0,"gpuCost":3,"totalCost":3}}]}`
	for window, want := range map[time.Duration]struct {
		asked  string
		hourly float64
	}{
		168 * time.Hour:  {"window=10080m", 3.0 / 168},
		90 * time.Minute: {"window=90m", 2},
		90 * time.Second: {"window=2m", 90}, // whole minutes only, so the cost is over what was asked
	} {
		c, asked := serve(t, "opencost", http.StatusOK, row)
		got, err := c.PodCosts(context.Background(), window)
		if err != nil {
			t.Fatal(err)
		}
		if a := got["a/b"]; !strings.HasSuffix((*asked)[0], want.asked) || !near(a.GPU, want.hourly) || !near(a.CPU, 0) {
			t.Errorf("%s: asked %q, got %+v", window, *asked, a)
		}
	}
}

func TestIdleGPUCost(t *testing.T) {
	c, asked := serve(t, "opencost", http.StatusOK, recorded(t, "idle.json"))
	got, err := c.IdleGPUCost(context.Background(), 10*time.Minute)
	if err != nil || !near(got, 0) {
		t.Errorf("got %+v, %v, want a known zero", got, err)
	}
	if want := "GET /allocation?accumulate=true&aggregate=cluster&includeIdle=true&window=10m"; (*asked)[0] != want {
		t.Errorf("asked %q, want %q", *asked, want)
	}

	c, _ = serve(t, "opencost", http.StatusOK, `{"code":200,"data":[{"__idle__":{"gpuCost":12}}]}`)
	if got, err := c.IdleGPUCost(context.Background(), 24*time.Hour); err != nil || !near(got, 0.5) {
		t.Errorf("got %+v, %v, want 0.5 an hour", got, err)
	}
	c, _ = serve(t, "opencost", http.StatusOK, `{"code":200,"data":[{"default-cluster":{"gpuCost":12}}]}`)
	if got, err := c.IdleGPUCost(context.Background(), 24*time.Hour); err != nil || got.Known {
		t.Errorf("got %+v, %v, want unknown without an idle row", got, err)
	}
}

func TestResponses(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		ok         bool
	}{
		{"no allocations", `{"code":200,"data":[{}]}`, http.StatusOK, true},
		{"no sets", `{"code":200,"data":[]}`, http.StatusOK, true},
		{"an empty set", `{"code":200,"data":[null]}`, http.StatusOK, true},
		{"an error status", `{"code":500,"data":[]}`, http.StatusInternalServerError, false},
		{"not JSON", `<html>`, http.StatusOK, false},
		{"JSON of something else", `{"status":"ok"}`, http.StatusOK, false},
		{"over the limit", `{"code":200,"data":[]}` + strings.Repeat(" ", maxBody), http.StatusOK, false},
	} {
		c, _ := serve(t, "opencost", tc.status, tc.body)
		if got, err := c.PodCosts(context.Background(), time.Hour); (err == nil) != tc.ok || len(got) != 0 {
			t.Errorf("%s: got %v, %v, want ok %v", tc.name, got, err, tc.ok)
		}
	}
}

func TestCancelled(t *testing.T) {
	c, _ := serve(t, "opencost", http.StatusOK, `{"code":200,"data":[]}`)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.PodCosts(ctx, time.Hour); err == nil {
		t.Error("a cancelled request gave no error")
	}
}
