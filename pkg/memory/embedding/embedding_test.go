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

package embedding

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestEmbedPostsTheOpenAIShapeAndOrdersByIndex(t *testing.T) {
	var got request
	var auth, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, path = r.Header.Get("Authorization"), r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&got)
		// Out of order on purpose: the client must place vectors by index.
		_, _ = w.Write([]byte(`{"object":"list","data":[{"object":"embedding","index":1,"embedding":[0,1]},` +
			`{"object":"embedding","index":0,"embedding":[1,0]}],"model":"m"}`))
	}))
	defer srv.Close()

	c := &Client{Endpoint: srv.URL + "/v1/", Model: "mockllm-embed", APIKey: "sk-x", Dimension: 2}
	vectors, err := c.Embed(context.Background(), []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	if path != "/v1/embeddings" || auth != "Bearer sk-x" || got.Model != "mockllm-embed" || len(got.Input) != 2 {
		t.Errorf("request path=%s auth=%s body=%+v", path, auth, got)
	}
	if vectors[0][0] != 1 || vectors[1][1] != 1 {
		t.Errorf("vectors = %v, want ordered by index", vectors)
	}
}

func TestEmbedRejectsWrongDimensionAndErrors(t *testing.T) {
	status := http.StatusOK
	body := `{"data":[{"index":0,"embedding":[1,2,3]}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := &Client{Endpoint: srv.URL, Model: "m", Dimension: 2}
	if _, err := c.Embed(context.Background(), []string{"a"}); err == nil {
		t.Fatal("a 3-d vector for a 2-d collection must be refused")
	}
	status, body = http.StatusUnauthorized, `{"error":{"message":"bad key"}}`
	if _, err := c.Embed(context.Background(), []string{"a"}); err == nil {
		t.Fatal("a 401 must be an error")
	}
	if vectors, err := c.Embed(context.Background(), nil); err != nil || vectors != nil {
		t.Errorf("no inputs: %v %v", vectors, err)
	}
}
