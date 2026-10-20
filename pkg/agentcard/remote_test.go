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
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

func TestParseRemote(t *testing.T) {
	both := `{"name":"remote","description":"Answers questions","protocolVersion":"0.3.0","url":"https://remote/a2a/",
		"preferredTransport":"JSONRPC","supportedInterfaces":[{"url":"https://remote/a2a/","protocolBinding":"JSONRPC","protocolVersion":"1.0"},
		{"url":"remote:443","protocolBinding":"GRPC","protocolVersion":"2.0"}],
		"capabilities":{"streaming":true},"skills":[{"id":"answer","name":"Answer","description":"answers","tags":["qa"]},{"name":"no id"}]}`
	r, err := ParseRemote([]byte(both))
	if err != nil {
		t.Fatal(err)
	}
	if r.Name != "remote" || r.Description != "Answers questions" || !r.Streaming {
		t.Errorf("identity = %+v", r)
	}
	if !reflect.DeepEqual(r.ProtocolVersions, []string{"0.3", "1.0"}) {
		t.Errorf("versions = %v, want the JSON-RPC ones only", r.ProtocolVersions)
	}
	if !reflect.DeepEqual(r.Skills, []platformv1beta1.AgentCardSkill{{ID: "answer", Name: "Answer", Description: "answers", Tags: []string{"qa"}}}) {
		t.Errorf("skills = %+v", r.Skills)
	}

	r, err = ParseRemote([]byte(`{"name":"old","url":"https://remote/","protocolVersion":"0.3.0"}`))
	if err != nil || !reflect.DeepEqual(r.ProtocolVersions, []string{"0.3"}) {
		t.Errorf("a v0.3 card naming no transport is JSON-RPC: %+v %v", r, err)
	}
	for _, bad := range []string{`not json`, `{"name":"grpc only","url":"remote:443","preferredTransport":"GRPC","protocolVersion":"0.3.0"}`} {
		if _, err := ParseRemote([]byte(bad)); err == nil {
			t.Errorf("ParseRemote(%s) = nil error, want a card the gateway cannot forward to refused", bad)
		}
	}
}

func TestToA2A_External(t *testing.T) {
	endpoint := "http://agentidp-gateway.agentidp-system.svc.cluster.local/a2a/team/remote/"
	now := metav1.Now()
	card := &platformv1beta1.AgentCard{
		ObjectMeta: metav1.ObjectMeta{Name: "remote", Namespace: "team"},
		Spec:       platformv1beta1.AgentCardSpec{AgentRef: "remote"},
		Status: platformv1beta1.AgentCardStatus{Endpoint: endpoint, Remote: &platformv1beta1.AgentCardRemote{
			URL: "https://remote/a2a/.well-known/agent-card.json", Description: "Answers questions", ProtocolVersions: []string{"1.0"},
			Skills: []platformv1beta1.AgentCardSkill{{ID: "answer", Name: "Answer"}}, FetchedAt: &now,
		}},
	}
	got := ToA2A(card)
	if got.Description != "Answers questions" {
		t.Errorf("description = %q, want the agent's own without a purpose", got.Description)
	}
	if len(got.SupportedInterfaces) != 1 || got.SupportedInterfaces[0].ProtocolVersion != "1.0" || got.SupportedInterfaces[0].URL != endpoint {
		t.Errorf("interfaces = %+v, want only what the agent answers, at the gateway", got.SupportedInterfaces)
	}
	if got.ProtocolVersion != "1.0" || got.Capabilities.Streaming {
		t.Errorf("protocolVersion = %q streaming = %v", got.ProtocolVersion, got.Capabilities.Streaming)
	}
	if len(got.Skills) != 1 || got.Skills[0].ID != "answer" || got.Skills[0].Tags == nil {
		t.Errorf("skills = %+v, want the agent's own (tags never null)", got.Skills)
	}
}
