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
	"fmt"
	"slices"
	"strconv"
	"strings"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// A2A protocol constants for the served card: its top-level fields are the v0.3 shape, and
// supportedInterfaces lists every version the agent answers (v1.0's shape).
const (
	A2AProtocolVersion = "0.3.0"
	// ExtensionURI identifies the Agent-IDP twin extension carried in
	// capabilities.extensions[] — the governance fields A2A itself has no slot for.
	ExtensionURI = "https://agentidp.io/a2a/extensions/agent-card/v1"
)

// A2ACard is the A2A AgentCard document, restricted to the fields Agent-IDP populates. It is
// the v0.3 shape the platform's harnesses and kagent speak, plus v1.0's supportedInterfaces
// (A2A v1.0 moved url/protocolVersion/preferredTransport there), so clients of either
// generation find the invocation URL.
type A2ACard struct {
	ProtocolVersion     string          `json:"protocolVersion"`
	Name                string          `json:"name"`
	Description         string          `json:"description"`
	URL                 string          `json:"url"`
	PreferredTransport  string          `json:"preferredTransport"`
	SupportedInterfaces []A2AInterface  `json:"supportedInterfaces,omitempty"`
	Version             string          `json:"version"`
	Capabilities        A2ACapabilities `json:"capabilities"`
	DefaultInputModes   []string        `json:"defaultInputModes"`
	DefaultOutputModes  []string        `json:"defaultOutputModes"`
	Skills              []A2ASkill      `json:"skills"`
}

// A2AInterface is one A2A v1.0 supportedInterfaces[] entry.
type A2AInterface struct {
	URL             string `json:"url"`
	ProtocolBinding string `json:"protocolBinding"`
	ProtocolVersion string `json:"protocolVersion"`
}

// A2ACapabilities is the card's capabilities object.
type A2ACapabilities struct {
	Streaming         bool           `json:"streaming"`
	PushNotifications bool           `json:"pushNotifications"`
	Extensions        []A2AExtension `json:"extensions,omitempty"`
}

// A2AExtension is one capabilities.extensions[] entry.
type A2AExtension struct {
	URI         string     `json:"uri"`
	Description string     `json:"description"`
	Required    bool       `json:"required"`
	Params      TwinParams `json:"params"`
}

// A2ASkill is one card skill — one per usable tool.
type A2ASkill struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
}

// TwinParams is the Agent-IDP extension payload: the AgentCard status fields that have no
// native A2A equivalent.
type TwinParams struct {
	Namespace          string                                `json:"namespace"`
	Owner              platformv1beta1.AgentCardOwner        `json:"owner"`
	CurrentState       platformv1beta1.Phase                 `json:"currentState,omitempty"`
	RiskScore          int32                                 `json:"riskScore"`
	RiskFactors        []string                              `json:"riskFactors,omitempty"`
	CostToDateUSD      string                                `json:"costToDateUSD,omitempty"`
	Policies           platformv1beta1.AgentCardPolicies     `json:"policies"`
	PermissionsSummary platformv1beta1.AgentCardPermissions  `json:"permissionsSummary"`
	MemoryBindings     []platformv1beta1.AgentCardMemory     `json:"memoryBindings,omitempty"`
	Dependencies       []platformv1beta1.AgentCardDependency `json:"dependencies,omitempty"`
	LastRefreshed      string                                `json:"lastRefreshed,omitempty"`
}

// ToA2A renders a projected AgentCard as the A2A discovery document. The card's URL is its
// projected endpoint (the gateway URL once agentgateway is enabled), and only tools that are
// bound appear as skills: advertising a tool the agent cannot currently reach would be false.
func ToA2A(card *platformv1beta1.AgentCard) A2ACard {
	st := card.Status
	description := st.Purpose
	if description == "" {
		description = fmt.Sprintf("Agent-IDP managed agent %s/%s", card.Namespace, card.Spec.AgentRef)
	}

	skills := []A2ASkill{}
	for _, c := range st.Capabilities {
		if !c.Bound {
			continue
		}
		tags := []string{strings.ToLower(c.Kind)}
		if c.CredentialSource != "" {
			tags = append(tags, "credential:"+c.CredentialSource)
		}
		desc := fmt.Sprintf("%s tool %q", c.Kind, c.Name)
		if len(c.ToolNames) > 0 {
			desc += " exposing " + strings.Join(c.ToolNames, ", ")
		}
		skills = append(skills, A2ASkill{ID: c.Name, Name: c.Name, Description: desc, Tags: tags})
	}

	params := TwinParams{
		Namespace:          card.Namespace,
		Owner:              st.Owner,
		CurrentState:       st.CurrentState,
		RiskScore:          st.RiskScore,
		RiskFactors:        st.RiskFactors,
		Policies:           st.Policies,
		PermissionsSummary: st.PermissionsSummary,
		MemoryBindings:     st.MemoryBindings,
		Dependencies:       st.Dependencies,
	}
	if st.CostToDateUSD != nil {
		params.CostToDateUSD = st.CostToDateUSD.AsDec().String()
	}
	if st.LastRefreshed != nil {
		params.LastRefreshed = st.LastRefreshed.UTC().Format("2006-01-02T15:04:05Z")
	}

	// Every agent the platform runs answers A2A 1.0 and 0.3 at its gateway endpoint: a harness
	// speaks both (the Agent Runtime Contract), and where an upstream speaks one — a class that
	// declares a2aVersions — the gateway's session router translates the
	// other. An External agent answers what its own card says: the gateway forwards to it as is.
	versions := []string{"1.0", "0.3"}
	protocolVersion := A2AProtocolVersion
	streaming := true
	if r := st.Remote; r != nil {
		versions, streaming = slices.Clone(r.ProtocolVersions), r.Streaming
		slices.Reverse(versions)
		if !slices.Contains(versions, "0.3") {
			protocolVersion = versions[0]
		}
		if st.Purpose == "" && r.Description != "" {
			description = r.Description
		}
		for _, s := range r.Skills {
			tags := s.Tags
			if tags == nil {
				tags = []string{}
			}
			skills = append(skills, A2ASkill{ID: s.ID, Name: s.Name, Description: s.Description, Tags: tags})
		}
	}
	var interfaces []A2AInterface
	if st.Endpoint != "" {
		for _, v := range versions {
			interfaces = append(interfaces, A2AInterface{URL: st.Endpoint, ProtocolBinding: "JSONRPC", ProtocolVersion: v})
		}
	}

	return A2ACard{
		SupportedInterfaces: interfaces,
		ProtocolVersion:     protocolVersion,
		Name:                card.Spec.AgentRef,
		Description:         description,
		URL:                 st.Endpoint,
		PreferredTransport:  "JSONRPC",
		Version:             strconv.FormatInt(st.AgentGeneration, 10),
		Capabilities: A2ACapabilities{
			// message/stream is served for every shape the platform runs since 2026-09-24: the
			// session router bridges kagent 1.0 instances to SSE and relays sandboxed harnesses' own
			// streams (ARC-9). An External agent streams if its card says it does.
			Streaming: streaming,
			// The gateway's session router delivers push notifications for every agent the
			// platform runs (C9); an External agent's own card says whether it does.
			PushNotifications: st.Remote == nil,
			Extensions: []A2AExtension{{
				URI:         ExtensionURI,
				Description: "Agent-IDP governance twin: ownership, policies, permissions, cost, and risk",
				Params:      params,
			}},
		},
		DefaultInputModes:  []string{"text/plain"},
		DefaultOutputModes: []string{"text/plain"},
		Skills:             skills,
	}
}
