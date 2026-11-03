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
	"context"
	"fmt"
	"strings"
)

// KeyAlias is the deterministic LiteLLM key_alias routersync uses for ManagedAgent ma in
// namespace ns — the identifier EnsureKey/DeleteKey use in place of ever storing or
// re-reading the raw key value server-side (see this package's doc comment).
func KeyAlias(namespace, name string) string { return fmt.Sprintf("ma-%s-%s", namespace, name) }

// SessionKeyAlias is the alias of a per-session virtual key: the agent's alias plus the
// AgentSession's name after a "+", which no namespace or object name can contain. LiteLLM
// stamps the alias on every span it emits (metadata.user_api_key_alias), so a call made
// with the session's key is attributed to both the agent and the session by that one
// attribute — the way a Substrate actor's model call, which carries no header of ours,
// still lands on its session (Part 1 S4).
func SessionKeyAlias(namespace, agent, session string) string {
	return KeyAlias(namespace, agent) + "+" + session
}

// SplitKeyAlias returns the agent alias and, for a SessionKeyAlias, the session name.
func SplitKeyAlias(alias string) (agentAlias, session string) {
	agentAlias, session, _ = strings.Cut(alias, "+")
	return agentAlias, session
}

// KeyOptions is the subset of LiteLLM's key attributes routersync manages.
type KeyOptions struct {
	// Models restricts this key to these LiteLLM model_name values.
	Models []string
	// MaxBudget caps total spend through this key, in USD. Nil means unbounded.
	MaxBudget *float64
	// TeamID attributes this key's spend to a team (see EnsureTeam), enabling budget
	// rollup at the tenant level in addition to the per-key cap.
	TeamID string
	// Metadata is stamped onto the key for observability (tenant/agent identifiers) —
	// never used for access control, only debugging/audit.
	Metadata map[string]string
}

// KeyResult is EnsureKey's outcome.
type KeyResult struct {
	// Key is the raw virtual-key secret. Only populated when Created is true — LiteLLM
	// never returns a previously-generated key's plaintext value again, which is exactly
	// why the caller must persist it (to a k8s Secret) the one time it's available.
	Key string
	// Created reports whether this call generated a new key (true) or updated an
	// existing one in place (false).
	Created bool
}

type generateKeyRequest struct {
	KeyAlias  string            `json:"key_alias"`
	Models    []string          `json:"models,omitempty"`
	MaxBudget *float64          `json:"max_budget,omitempty"`
	TeamID    string            `json:"team_id,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

type generateKeyResponse struct {
	Key string `json:"key"`
}

// EnsureKey converges LiteLLM's virtual key for alias to the given options: updates it in place
// (by alias, never re-deriving or requesting the raw value) if present, generates it if absent.
// Idempotent and safe to call every reconcile. Update goes first because that is the steady state:
// generating first meant every reconcile made a call LiteLLM answered with a 400 and logged as an
// ERROR ("Key with alias ... already exists"). Update answers 404 "Key not found" for an alias it
// does not know (probed live, 2026-11-03), which is the cue to generate.
func (c *Client) EnsureKey(ctx context.Context, alias string, opts KeyOptions) (KeyResult, error) {
	req := generateKeyRequest{
		KeyAlias: alias, Models: opts.Models, MaxBudget: opts.MaxBudget, TeamID: opts.TeamID, Metadata: opts.Metadata,
	}

	err := c.do(ctx, "POST", "/key/update", req, nil)
	if err == nil {
		return KeyResult{Created: false}, nil
	}
	if !IsNotFound(err) {
		return KeyResult{}, fmt.Errorf("updating key %q: %w", alias, err)
	}

	var resp generateKeyResponse
	err = c.do(ctx, "POST", "/key/generate", req, &resp)
	if err == nil {
		return KeyResult{Key: resp.Key, Created: true}, nil
	}
	if !IsAlreadyExists(err) {
		return KeyResult{}, fmt.Errorf("generating key %q: %w", alias, err)
	}

	// Another reconcile created it between our update and our generate: it exists now, so update.
	if err := c.do(ctx, "POST", "/key/update", req, nil); err != nil {
		return KeyResult{}, fmt.Errorf("updating key %q: %w", alias, err)
	}
	return KeyResult{Created: false}, nil
}

// DeleteKey deletes the key identified by alias. Idempotent: unlike /team/delete's 404 for
// an absent alias (verified empirically), /key/delete ALSO 404s on an unknown alias
// ("No keys found") — this method treats that as success, since Teardown must tolerate
// being called repeatedly, including for a key that was already deleted or never created.
func (c *Client) DeleteKey(ctx context.Context, alias string) error {
	req := struct {
		KeyAliases []string `json:"key_aliases"`
	}{KeyAliases: []string{alias}}
	if err := c.do(ctx, "POST", "/key/delete", req, nil); err != nil && !IsNotFound(err) {
		return err
	}
	return nil
}
