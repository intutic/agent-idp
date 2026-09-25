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

package milvus

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// fakeMilvus records every REST call and answers from a script keyed by path.
type fakeMilvus struct {
	calls   []string
	bodies  map[string][]map[string]any
	answers map[string]string
	auth    string
}

func newFakeMilvus(t *testing.T) (*fakeMilvus, *httptest.Server) {
	f := &fakeMilvus{bodies: map[string][]map[string]any{}, answers: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.auth = r.Header.Get("Authorization")
		path := r.URL.Path[len("/v2/vectordb/"):]
		f.calls = append(f.calls, path)
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("%s: body is not JSON: %s", path, raw)
		}
		f.bodies[path] = append(f.bodies[path], body)
		w.Header().Set("Content-Type", "application/json")
		if answer, ok := f.answers[path]; ok {
			_, _ = w.Write([]byte(answer))
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func TestCreateCollectionShapesTheSchemaIndexAndLoad(t *testing.T) {
	f, srv := newFakeMilvus(t)
	f.answers["collections/has"] = `{"code":0,"data":{"has":false}}`
	c := &Client{URI: srv.URL, Username: "root", Password: "Milvus"}
	if err := c.CreateCollection(context.Background(), "mb_ns_a", 64); err != nil {
		t.Fatal(err)
	}
	if f.auth != "Bearer root:Milvus" {
		t.Errorf("auth = %q", f.auth)
	}
	want := []string{"collections/has", "collections/create", "collections/load"}
	if len(f.calls) != 3 || f.calls[0] != want[0] || f.calls[1] != want[1] || f.calls[2] != want[2] {
		t.Fatalf("calls = %v, want %v", f.calls, want)
	}
	create := f.bodies["collections/create"][0]
	if create["dbName"] != "default" || create["collectionName"] != "mb_ns_a" {
		t.Errorf("create body = %v", create)
	}
	schema := create["schema"].(map[string]any)
	fields := schema["fields"].([]any)
	if len(fields) != 4 {
		t.Fatalf("fields = %v", fields)
	}
	vec := fields[1].(map[string]any)
	if vec["dataType"] != "FloatVector" || vec["elementTypeParams"].(map[string]any)["dim"] != "64" {
		t.Errorf("vector field = %v", vec)
	}
	index := create["indexParams"].([]any)[0].(map[string]any)
	if index["metricType"] != "COSINE" || index["fieldName"] != FieldEmbedding {
		t.Errorf("index = %v", index)
	}

	f.calls = nil
	f.answers["collections/has"] = `{"code":0,"data":{"has":true}}`
	if err := c.CreateCollection(context.Background(), "mb_ns_a", 64); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 2 || f.calls[1] != "collections/load" {
		t.Errorf("an existing collection is only loaded: calls = %v", f.calls)
	}
}

func TestSearchGetAndUpsertUnwrapMilvusReplies(t *testing.T) {
	f, srv := newFakeMilvus(t)
	f.answers["entities/search"] = `{"code":0,"cost":0,"data":[{"distance":0.99,"id":"n1","payload":"{\"text\":\"purple llama\"}"}],"topks":[1]}`
	f.answers["entities/query"] = `{"code":0,"data":[{"id":"n2","payload":"{\"text\":\"dark mode\"}"}]}`
	c := &Client{URI: srv.URL, Username: "u", Password: "p", Database: "tenant"}

	hits, err := c.Search(context.Background(), "mb_ns_a", []float32{1, 0}, 3)
	if err != nil || len(hits) != 1 || hits[0].ID != "n1" || string(hits[0].Payload) != `{"text":"purple llama"}` || hits[0].Distance != 0.99 {
		t.Fatalf("search = %+v, %v", hits, err)
	}
	search := f.bodies["entities/search"][0]
	if search["annsField"] != FieldEmbedding || search["dbName"] != "tenant" || search["consistencyLevel"] != "Strong" || search["limit"].(float64) != 3 {
		t.Errorf("search body = %v", search)
	}

	payload, found, err := c.Get(context.Background(), "mb_ns_a", "n2")
	if err != nil || !found || string(payload) != `{"text":"dark mode"}` {
		t.Fatalf("get = %s %v %v", payload, found, err)
	}
	query := f.bodies["entities/query"][0]
	if query["filter"] != `id == "n2"` || query["consistencyLevel"] != "Strong" {
		t.Errorf("get must be a Strong query on the id: %v", query)
	}
	f.answers["entities/query"] = `{"code":0,"data":[]}`
	if _, found, err := c.Get(context.Background(), "mb_ns_a", `mis"sing`); err != nil || found {
		t.Errorf("missing id: found=%v err=%v", found, err)
	}
	if got := f.bodies["entities/query"][1]["filter"]; got != `id == "mis\"sing"` {
		t.Errorf("filter must quote the id: %v", got)
	}
	f.answers["entities/query"] = `{"code":0,"data":[{"count(*)":2}]}`

	row3 := Row{ID: "n3", Embedding: []float32{0, 1}, Payload: json.RawMessage(`{"text":"x"}`), CreatedAt: 7}
	if err := c.Upsert(context.Background(), "mb_ns_a", []Row{row3}); err != nil {
		t.Fatal(err)
	}
	row := f.bodies["entities/upsert"][0]["data"].([]any)[0].(map[string]any)
	if row[FieldID] != "n3" || row[FieldCreatedAt].(float64) != 7 {
		t.Errorf("upsert row = %v", row)
	}

	n, err := c.RowCount(context.Background(), "mb_ns_a")
	if err != nil || n != 2 {
		t.Errorf("rowcount = %d, %v", n, err)
	}
}

func TestEnsureUserGrantsReadWriteOnExactlyTheCollection(t *testing.T) {
	f, srv := newFakeMilvus(t)
	f.answers["users/list"] = `{"code":0,"data":["root","mb_ns_a_user"]}`
	f.answers["roles/list"] = `{"code":0,"data":["admin","public"]}`
	c := &Client{URI: srv.URL, Username: "root", Password: "Milvus"}
	if err := c.EnsureUser(context.Background(), "mb_ns_a_user", "pw", "mb_ns_a_role", "mb_ns_a"); err != nil {
		t.Fatal(err)
	}
	want := []string{"users/list", "users/drop", "users/create", "roles/list", "roles/create", "roles/grant_privilege_v2", "users/grant_role"}
	if len(f.calls) != len(want) {
		t.Fatalf("calls = %v, want %v", f.calls, want)
	}
	for i := range want {
		if f.calls[i] != want[i] {
			t.Fatalf("calls = %v, want %v", f.calls, want)
		}
	}
	grant := f.bodies["roles/grant_privilege_v2"][0]
	if grant["privilege"] != "CollectionReadWrite" || grant["collectionName"] != "mb_ns_a" || grant["roleName"] != "mb_ns_a_role" {
		t.Errorf("grant = %v", grant)
	}
	if _, ok := f.bodies["users/create"][0]["dbName"]; ok {
		t.Error("user calls must not carry dbName")
	}
}

func TestErrorsCarryMilvusCodesAndPermissionDeniedIsRecognised(t *testing.T) {
	f, srv := newFakeMilvus(t)
	f.answers["entities/search"] = `{"code":65535,"message":"rpc error: code = PermissionDenied desc = PrivilegeSearch: ` +
		`permission deny to mb_a_user in the default database"}`
	f.answers["collections/list"] = `{"code":1800,"message":"user hasn't authenticated"}`
	c := &Client{URI: srv.URL, Username: "u", Password: "p"}
	_, err := c.Search(context.Background(), "mb_b", []float32{1}, 1)
	if !IsPermissionDenied(err) {
		t.Fatalf("want a permission denial, got %v", err)
	}
	err = c.post(context.Background(), "collections/list", nil, nil)
	if !IsPermissionDenied(err) {
		t.Fatalf("want an authentication failure to read as denied, got %v", err)
	}
}

func TestCollectionNameIsAMilvusIdentifierAndUserNamesFitMilvusLimits(t *testing.T) {
	mb := &platformv1beta1.MemoryBinding{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "agent.memory-1"}}
	if got := CollectionName(mb); got != "mb_team_a_agent_memory_1" {
		t.Errorf("CollectionName = %q", got)
	}
	long := &platformv1beta1.MemoryBinding{ObjectMeta: metav1.ObjectMeta{Namespace: "a-rather-long-namespace-name", Name: "an-even-longer-memory-binding-name"}}
	for _, name := range []string{userName(long), roleName(long)} {
		if len(name) > 32 {
			t.Errorf("%q is %d characters; Milvus caps user names at 32", name, len(name))
		}
	}
	if userName(long) == userName(mb) || userName(long) == roleName(long) {
		t.Error("names must differ per binding and per kind")
	}
}
