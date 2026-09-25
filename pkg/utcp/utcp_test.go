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

package utcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const goodManual = `{"utcp_version":"1.0","manual_version":"1.0.0","tools":[
 {"name":"echo","description":"Echoes text","inputs":{"type":"object","properties":{"text":{"type":"string"}}},
  "tool_call_template":{"call_template_type":"http","url":"http://mock-utcp:8080/echo","http_method":"POST","content_type":"application/json"}},
 {"name":"time","description":"Current time","tool_call_template":{"call_template_type":"http","url":"https://mock-utcp/time","http_method":"GET"}}
]}`

func TestFetchSendsTheBearerAndParsesTheManual(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(goodManual))
	}))
	defer srv.Close()
	m, err := Fetch(context.Background(), nil, srv.URL+"/utcp", "tok")
	if err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer tok" {
		t.Errorf("auth = %q", auth)
	}
	if names := m.ToolNames(); len(names) != 2 || names[0] != "echo" || names[1] != "time" {
		t.Errorf("tools = %v", names)
	}
	if m.Tools[0].CallTemplate.HTTPMethod != "POST" || m.Tools[0].CallTemplate.URL != "http://mock-utcp:8080/echo" {
		t.Errorf("call template = %+v", m.Tools[0].CallTemplate)
	}
}

func TestFetchRefusesNon2xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	defer srv.Close()
	if _, err := Fetch(context.Background(), nil, srv.URL, ""); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("want a 401 error, got %v", err)
	}
}

func TestValidateNamesWhatIsWrong(t *testing.T) {
	cases := map[string]string{
		`{"tools":[{"name":"a","tool_call_template":{"call_template_type":"http","url":"http://x","http_method":"GET"}}]}`: "utcp_version",
		`{"utcp_version":"1.0","tools":[]}`: "no tools",
		`{"utcp_version":"1.0","tools":[{"tool_call_template":{"call_template_type":"http","url":"http://x","http_method":"GET"}}]}`: "no name",
		`{"utcp_version":"1.0","tools":[{"name":"a","tool_call_template":{"call_template_type":"http","url":"http://x","http_method":"GET"}},` +
			`{"name":"a","tool_call_template":{"call_template_type":"http","url":"http://y","http_method":"GET"}}]}`: "twice",
		`{"utcp_version":"1.0","tools":[{"name":"a","tool_call_template":{"call_template_type":"sse","url":"http://x","http_method":"GET"}}]}`: "only http",
		`{"utcp_version":"1.0","tools":[{"name":"a","tool_call_template":{"call_template_type":"http","url":"ftp://x","http_method":"GET"}}]}`: "http(s) url",
		`{"utcp_version":"1.0","tools":[{"name":"a","tool_call_template":{"call_template_type":"http","url":"http://x"}}]}`:                    "http_method",
		`not json`: "not JSON",
	}
	for raw, want := range cases {
		_, err := Parse([]byte(raw))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse(%s) = %v, want an error mentioning %q", raw, err, want)
		}
	}
	if _, err := Parse([]byte(goodManual)); err != nil {
		t.Errorf("good manual refused: %v", err)
	}
}
