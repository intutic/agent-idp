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

package conformance

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWithBearerSendsTheTokenToTheAgentOnly(t *testing.T) {
	seen := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen[r.URL.Path] = r.Header.Get("Authorization")
	}))
	defer srv.Close()
	c := withBearer(srv.Client(), srv.URL+"/a2a/team/helper/", "tok")
	for _, path := range []string{"/a2a/team/helper/", "/debug/requests"} {
		resp, err := c.Get(srv.URL + path) //nolint:noctx // test
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	if seen["/a2a/team/helper/"] != "Bearer tok" || seen["/debug/requests"] != "" {
		t.Errorf("Authorization seen = %v: the agent's endpoint gets the token, the model's log does not", seen)
	}
}
