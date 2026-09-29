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

package gatewayextproc

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestJWKSRelayCachesAndServesTheLastGoodKeys(t *testing.T) {
	calls, fail := 0, false
	relay := &JWKSRelay{TTL: time.Hour, Fetch: func(context.Context) ([]byte, error) {
		calls++
		if fail {
			return nil, errors.New("apiserver down")
		}
		return []byte(`{"keys":[{"kid":"k1"}]}`), nil
	}}
	srv := httptest.NewServer(relay)
	defer srv.Close()
	get := func() (int, string) {
		resp, err := http.Get(srv.URL + JWKSRelayPath) //nolint:noctx // test
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := get(); code != 200 || body != `{"keys":[{"kid":"k1"}]}` {
		t.Fatalf("GET = %d %s", code, body)
	}
	get()
	if calls != 1 {
		t.Errorf("fetches = %d, want the cached copy served", calls)
	}
	relay.TTL, fail = 0, true
	if code, _ := get(); code != 200 {
		t.Errorf("GET while the API server is down = %d, want the last good keys", code)
	}

	empty := httptest.NewServer(&JWKSRelay{TTL: time.Hour, Fetch: func(context.Context) ([]byte, error) { return nil, errors.New("down") }})
	defer empty.Close()
	resp, err := http.Get(empty.URL + JWKSRelayPath) //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("no keys ever fetched: %d, want 502", resp.StatusCode)
	}
}
