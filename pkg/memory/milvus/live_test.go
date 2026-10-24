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
	"fmt"
	"os"
	"testing"
	"time"
)

// TestLive runs a binding's whole life against a real Milvus with authorization on (the chart's
// standalone, MILVUS_TEST_URL; root's password Milvus by default): a collection, a user scoped to
// it, writes, reads and a search as that user, a refusal on another collection, and teardown. Run
// it against each Milvus release before pinning one (2026-10-23: v2.6.25 and v3.0.2).
func TestLive(t *testing.T) {
	uri := os.Getenv("MILVUS_TEST_URL")
	if uri == "" {
		t.Skip("MILVUS_TEST_URL not set — skipping the live Milvus test")
	}
	ctx := context.Background()
	admin := &Client{URI: uri, Username: "root", Password: "Milvus"}
	suffix := fmt.Sprint(time.Now().UnixNano())
	mine, other := "m_live_"+suffix, "m_other_"+suffix
	user, role, password := "u_live_"+suffix, "r_live_"+suffix, "pw-"+suffix

	for _, c := range []string{mine, other} {
		if err := admin.CreateCollection(ctx, c, 4); err != nil {
			t.Fatalf("CreateCollection(%s): %v", c, err)
		}
		if err := admin.CreateCollection(ctx, c, 4); err != nil {
			t.Fatalf("CreateCollection(%s) again must be a no-op: %v", c, err)
		}
	}
	t.Cleanup(func() {
		_ = admin.DropUser(ctx, user, role, mine)
		_ = admin.DropCollection(ctx, mine)
		_ = admin.DropCollection(ctx, other)
	})
	if err := admin.EnsureUser(ctx, user, password, role, mine); err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	if err := admin.EnsureUser(ctx, user, password, role, mine); err != nil {
		t.Fatalf("EnsureUser again must converge: %v", err)
	}

	bound := &Client{URI: uri, Username: user, Password: password}
	rows := []Row{
		{ID: "a", Embedding: []float32{1, 0, 0, 0}, Payload: json.RawMessage(`{"text":"alpha"}`), CreatedAt: 1},
		{ID: "b", Embedding: []float32{0, 1, 0, 0}, Payload: json.RawMessage(`{"text":"beta"}`), CreatedAt: 2},
	}
	if err := bound.Upsert(ctx, mine, rows); err != nil {
		t.Fatalf("Upsert as the bound user: %v", err)
	}
	var count int64
	for range 30 { // writes become visible to queries shortly after
		var err error
		if count, err = bound.RowCount(ctx, mine); err != nil {
			t.Fatalf("RowCount: %v", err)
		}
		if count == 2 {
			break
		}
		time.Sleep(time.Second)
	}
	if count != 2 {
		t.Fatalf("RowCount = %d, want 2", count)
	}
	payload, found, err := bound.Get(ctx, mine, "b")
	if err != nil || !found {
		t.Fatalf("Get(b) = %s, %v, %v", payload, found, err)
	}
	var got struct{ Text string }
	if err := json.Unmarshal(payload, &got); err != nil || got.Text != "beta" {
		t.Errorf("Get(b) payload = %s, want beta", payload)
	}
	hits, err := bound.Search(ctx, mine, []float32{0.9, 0.1, 0, 0}, 1)
	if err != nil || len(hits) != 1 || hits[0].ID != "a" {
		t.Fatalf("Search = %+v, %v; want a first", hits, err)
	}

	if err := bound.Upsert(ctx, other, rows[:1]); !IsPermissionDenied(err) {
		t.Errorf("Upsert on another collection = %v, want a permission refusal", err)
	}
	if err := admin.DropUser(ctx, user, role, mine); err != nil {
		t.Fatalf("DropUser: %v", err)
	}
	if _, err := bound.RowCount(ctx, mine); !IsPermissionDenied(err) {
		t.Errorf("RowCount after DropUser = %v, want refused", err)
	}
}
