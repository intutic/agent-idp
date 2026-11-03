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

package litellm

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

const (
	testMasterKey  = "sk-test-master"
	testTeamID     = "tenant-acme"
	testErrCodeKey = "code"
	testErrKey     = "error"
)

// newTestServer builds an httptest.Server (auto-closed on test cleanup) whose responses are
// driven by handler, and returns a Client pointed at it. Every request's Authorization
// header is asserted against testMasterKey so a missing/wrong header fails loudly rather
// than silently.
func newTestServer(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+testMasterKey {
			t.Errorf("Authorization header = %q, want %q", got, "Bearer "+testMasterKey)
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	return NewClient(srv.URL, testMasterKey, nil)
}

func writeJSON(t *testing.T, w http.ResponseWriter, status int, v any) {
	t.Helper()
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Fatal(err)
	}
}

func notFoundBody() map[string]any {
	return map[string]any{testErrKey: map[string]any{testErrCodeKey: "404"}}
}

func TestEnsureTeam_CreatesWhenAbsent(t *testing.T) {
	var sawNew bool
	c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/team/info":
			writeJSON(t, w, http.StatusNotFound, notFoundBody())
		case r.Method == http.MethodPost && r.URL.Path == "/team/new":
			sawNew = true
			var req newOrUpdateTeamRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.TeamID != testTeamID {
				t.Errorf("team_id = %q, want %q", req.TeamID, testTeamID)
			}
			writeJSON(t, w, http.StatusOK, Team{TeamID: req.TeamID, TeamAlias: req.TeamAlias})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	})

	budget := 100.0
	team, err := c.EnsureTeam(t.Context(), testTeamID, testTeamID, &budget, nil)
	if err != nil {
		t.Fatalf("EnsureTeam: %v", err)
	}
	if !sawNew {
		t.Error("expected POST /team/new to be called")
	}
	if team.TeamID != testTeamID {
		t.Errorf("team.TeamID = %q, want %q", team.TeamID, testTeamID)
	}
}

func TestEnsureTeam_UpdatesWhenPresent(t *testing.T) {
	var sawUpdate bool
	c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/team/info":
			writeJSON(t, w, http.StatusOK, teamInfoResponse{TeamInfo: Team{TeamID: testTeamID}})
		case r.Method == http.MethodPost && r.URL.Path == "/team/update":
			sawUpdate = true
			writeJSON(t, w, http.StatusOK, map[string]any{"data": Team{TeamID: testTeamID, MaxBudget: 200}})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	})

	budget := 200.0
	team, err := c.EnsureTeam(t.Context(), testTeamID, testTeamID, &budget, nil)
	if err != nil {
		t.Fatalf("EnsureTeam: %v", err)
	}
	if !sawUpdate {
		t.Error("expected POST /team/update to be called, not /team/new")
	}
	if team.MaxBudget != 200 {
		t.Errorf("team.MaxBudget = %v, want 200", team.MaxBudget)
	}
}

// keyNotFound is LiteLLM's answer to /key/update for an alias it does not know (probed live, 2026-11-03).
func keyNotFound(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	writeJSON(t, w, http.StatusNotFound, map[string]any{
		testErrKey: map[string]any{
			"message": "Key not found. No key with key_alias='ma-default-coding-helper'.",
			"type":    "not_found_error", "param": "key_alias", testErrCodeKey: "404",
		},
	})
}

func keyAlreadyExists(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	writeJSON(t, w, http.StatusBadRequest, map[string]any{
		testErrKey: map[string]any{
			"message": "Key with alias 'ma-default-coding-helper' already exists. " +
				"Unique key aliases across all keys are required.",
			"type": "bad_request_error", "param": "key_alias", testErrCodeKey: "400",
		},
	})
}

func TestEnsureKey_CreatesWhenAbsent(t *testing.T) {
	var paths []string
	c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/key/update":
			keyNotFound(t, w)
		case "/key/generate":
			writeJSON(t, w, http.StatusOK, generateKeyResponse{Key: "sk-generated-123"})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	})

	result, err := c.EnsureKey(t.Context(), "ma-default-coding-helper", KeyOptions{Models: []string{"mockllm"}})
	if err != nil {
		t.Fatalf("EnsureKey: %v", err)
	}
	if !result.Created || result.Key != "sk-generated-123" {
		t.Errorf("result = %+v, want Created=true Key=sk-generated-123", result)
	}
	if len(paths) != 2 || paths[0] != "/key/update" || paths[1] != "/key/generate" {
		t.Errorf("requests = %v, want update then generate", paths)
	}
}

// The steady state of every reconcile: one call, and no failed /key/generate for LiteLLM to log as an error.
func TestEnsureKey_UpdatesAnExistingKeyWithoutTryingToGenerateIt(t *testing.T) {
	var paths []string
	c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.URL.Path != "/key/update" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	})

	result, err := c.EnsureKey(t.Context(), "ma-default-coding-helper", KeyOptions{Models: []string{"mockllm"}})
	if err != nil {
		t.Fatalf("EnsureKey: %v", err)
	}
	if result.Created {
		t.Error("expected Created=false for a key that already existed")
	}
	if len(paths) != 1 {
		t.Errorf("requests = %v, want exactly one /key/update", paths)
	}
}

// Two reconciles racing to create the same key: the loser's generate says "already exists" and it updates instead.
func TestEnsureKey_LosingACreateRaceFallsBackToUpdate(t *testing.T) {
	var paths []string
	updates := 0
	c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/key/update":
			updates++
			if updates == 1 {
				keyNotFound(t, w)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/key/generate":
			keyAlreadyExists(t, w)
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	})

	result, err := c.EnsureKey(t.Context(), "ma-default-coding-helper", KeyOptions{Models: []string{"mockllm"}})
	if err != nil {
		t.Fatalf("EnsureKey: %v", err)
	}
	if result.Created {
		t.Error("expected Created=false after losing the create race")
	}
	if len(paths) != 3 {
		t.Errorf("requests = %v, want update, generate, update", paths)
	}
}

func TestEnsureKey_PropagatesOtherErrors(t *testing.T) {
	c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusInternalServerError, map[string]any{testErrKey: "database unavailable"})
	})

	if _, err := c.EnsureKey(t.Context(), "ma-x", KeyOptions{}); err == nil {
		t.Fatal("expected an error for a 500 response")
	}
}

func TestDeleteKey_TreatsNotFoundAsSuccess(t *testing.T) {
	c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusNotFound, map[string]any{
			testErrKey: map[string]any{"message": "No keys found", testErrCodeKey: "404"},
		})
	})

	if err := c.DeleteKey(t.Context(), "ma-does-not-exist"); err != nil {
		t.Errorf("DeleteKey on an absent alias should succeed, got: %v", err)
	}
}

func TestDeleteTeam_TreatsNotFoundAsSuccess(t *testing.T) {
	c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusNotFound, map[string]any{"detail": map[string]any{"error": "Team not found"}})
	})

	if err := c.DeleteTeam(t.Context(), "tenant-does-not-exist"); err != nil {
		t.Errorf("DeleteTeam on an absent team should succeed, got: %v", err)
	}
}

func TestIsAlreadyExists_OnlyMatchesKeyAliasConflict(t *testing.T) {
	notMatched := &APIError{StatusCode: http.StatusBadRequest, Body: `{"error":"something else"}`}
	if IsAlreadyExists(notMatched) {
		t.Error("a 400 without 'already exists' should not match IsAlreadyExists")
	}
	matched := &APIError{
		StatusCode: http.StatusBadRequest,
		Body:       `{"error":{"message":"Key with alias 'x' already exists."}}`,
	}
	if !IsAlreadyExists(matched) {
		t.Error("a 400 with 'already exists' should match IsAlreadyExists")
	}
}
