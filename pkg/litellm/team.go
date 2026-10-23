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

// TeamID is the deterministic LiteLLM team_id routersync uses for tenant t — passed
// explicitly on creation (see this package's doc comment: team_alias is not a safe
// idempotency key, but team_id, when client-supplied, is).
func TeamID(tenantName string) string { return "tenant-" + tenantName }

// TenantFromTeamID is TeamID's inverse: the Tenant name a team id belongs to. An id without
// TeamID's prefix is returned as is.
func TenantFromTeamID(teamID string) string { return strings.TrimPrefix(teamID, "tenant-") }

// Team is the subset of LiteLLM's team object routersync reads back.
type Team struct {
	TeamID    string  `json:"team_id"`
	TeamAlias string  `json:"team_alias"`
	MaxBudget float64 `json:"max_budget"`
}

type teamInfoResponse struct {
	TeamInfo Team `json:"team_info"`
}

type newOrUpdateTeamRequest struct {
	TeamID    string   `json:"team_id"`
	TeamAlias string   `json:"team_alias,omitempty"`
	MaxBudget *float64 `json:"max_budget,omitempty"`
	Models    []string `json:"models,omitempty"`
}

// EnsureTeam converges LiteLLM's team object for teamID to (teamAlias, maxBudget, models):
// creates it if absent, updates it in place if present. Idempotent and safe to call every
// reconcile — see this package's doc comment for why team_id (not team_alias) is the
// existence check.
func (c *Client) EnsureTeam(
	ctx context.Context, teamID, teamAlias string, maxBudget *float64, models []string,
) (Team, error) {
	_, err := c.GetTeam(ctx, teamID)
	switch {
	case IsNotFound(err):
		var team Team
		req := newOrUpdateTeamRequest{TeamID: teamID, TeamAlias: teamAlias, MaxBudget: maxBudget, Models: models}
		if err := c.do(ctx, "POST", "/team/new", req, &team); err != nil {
			return Team{}, fmt.Errorf("creating team %q: %w", teamID, err)
		}
		return team, nil
	case err != nil:
		return Team{}, fmt.Errorf("checking team %q: %w", teamID, err)
	default:
		var resp struct {
			Data Team `json:"data"`
		}
		req := newOrUpdateTeamRequest{TeamID: teamID, TeamAlias: teamAlias, MaxBudget: maxBudget, Models: models}
		if err := c.do(ctx, "POST", "/team/update", req, &resp); err != nil {
			return Team{}, fmt.Errorf("updating team %q: %w", teamID, err)
		}
		return resp.Data, nil
	}
}

// GetTeam fetches team teamID. Returns an error satisfying IsNotFound when it doesn't exist.
func (c *Client) GetTeam(ctx context.Context, teamID string) (Team, error) {
	var resp teamInfoResponse
	if err := c.do(ctx, "GET", "/team/info?team_id="+teamID, nil, &resp); err != nil {
		return Team{}, err
	}
	return resp.TeamInfo, nil
}

// DeleteTeam deletes teamID. Idempotent: an already-absent team_id 404s ("Team not found",
// verified empirically) rather than silently succeeding — this method treats that as
// success, since Teardown must tolerate being called repeatedly.
func (c *Client) DeleteTeam(ctx context.Context, teamID string) error {
	req := struct {
		TeamIDs []string `json:"team_ids"`
	}{TeamIDs: []string{teamID}}
	if err := c.do(ctx, "POST", "/team/delete", req, nil); err != nil && !IsNotFound(err) {
		return err
	}
	return nil
}
