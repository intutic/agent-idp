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

package agentcard

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// remoteCard is the part of an A2A card (v0.3 or v1.0 shape) ParseRemote reads.
type remoteCard struct {
	Name                string `json:"name"`
	Description         string `json:"description"`
	ProtocolVersion     string `json:"protocolVersion"`
	URL                 string `json:"url"`
	PreferredTransport  string `json:"preferredTransport"`
	SupportedInterfaces []struct {
		ProtocolBinding string `json:"protocolBinding"`
		ProtocolVersion string `json:"protocolVersion"`
	} `json:"supportedInterfaces"`
	Capabilities struct {
		Streaming bool `json:"streaming"`
	} `json:"capabilities"`
	Skills []struct {
		ID          string   `json:"id"`
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Tags        []string `json:"tags"`
	} `json:"skills"`
}

// ParseRemote reads an External agent's own A2A card: its name, description, skills,
// streaming, and the A2A versions it answers over JSON-RPC — the top-level url/protocolVersion
// of the v0.3 shape (a card that names no transport there is JSON-RPC, the A2A default), and
// each JSONRPC supportedInterfaces entry of the v1.0 shape — as "major.minor".
func ParseRemote(doc []byte) (platformv1beta1.AgentCardRemote, error) {
	var c remoteCard
	if err := json.Unmarshal(doc, &c); err != nil {
		return platformv1beta1.AgentCardRemote{}, fmt.Errorf("the agent's card is not an A2A card: %w", err)
	}
	r := platformv1beta1.AgentCardRemote{Name: c.Name, Description: c.Description, Streaming: c.Capabilities.Streaming}
	addVersion := func(v string) {
		if v = majorMinor(v); v != "" && !slices.Contains(r.ProtocolVersions, v) {
			r.ProtocolVersions = append(r.ProtocolVersions, v)
		}
	}
	if c.URL != "" && (c.PreferredTransport == "" || strings.EqualFold(c.PreferredTransport, "JSONRPC")) {
		addVersion(c.ProtocolVersion)
	}
	for _, i := range c.SupportedInterfaces {
		if strings.EqualFold(i.ProtocolBinding, "JSONRPC") {
			addVersion(i.ProtocolVersion)
		}
	}
	slices.Sort(r.ProtocolVersions)
	if len(r.ProtocolVersions) == 0 {
		return platformv1beta1.AgentCardRemote{}, fmt.Errorf("the agent's card advertises no A2A JSON-RPC interface, which is what the gateway forwards")
	}
	for _, s := range c.Skills {
		if s.ID == "" {
			continue
		}
		r.Skills = append(r.Skills, platformv1beta1.AgentCardSkill{ID: s.ID, Name: s.Name, Description: s.Description, Tags: s.Tags})
	}
	return r, nil
}

// majorMinor turns "0.3.0" or "1.0" into "0.3" or "1.0"; "" for anything else.
func majorMinor(v string) string {
	parts := strings.SplitN(strings.TrimSpace(v), ".", 3)
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return ""
	}
	return parts[0] + "." + parts[1]
}
