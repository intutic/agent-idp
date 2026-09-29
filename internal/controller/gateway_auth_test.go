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

package controller

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/intutic/agent-idp/pkg/gateway"
)

func TestInboundAuthProviders(t *testing.T) {
	issuer := func() (string, error) { return "https://kubernetes.default.svc.cluster.local", nil }
	env := func(kv map[string]string) func(string) string { return func(k string) string { return kv[k] } }
	const relay = "http://agentidp-gateway-extproc.agentidp-system.svc.cluster.local:8080/jwks/kubernetes"
	dex := `[{"issuer":"https://localhost:8091/dex","audiences":["agentidp-gateway"],"jwksURL":"http://dex.agentidp-system.svc.cluster.local:5556/dex/keys"}]`

	for _, open := range []map[string]string{{}, {"GATEWAY_INBOUND_AUTH": "none", "GATEWAY_AUTH_PROVIDERS": dex}} {
		if got, err := InboundAuthProviders(env(open), issuer); err != nil || got != nil {
			t.Errorf("%v: %v, %v; want open routes", open, got, err)
		}
	}
	got, err := InboundAuthProviders(env(map[string]string{"GATEWAY_INBOUND_AUTH": "jwt", "GATEWAY_AUTH_KUBERNETES_JWKS_URL": relay, "GATEWAY_AUTH_PROVIDERS": dex}), issuer)
	want := []gateway.JWTProvider{
		{Issuer: "https://kubernetes.default.svc.cluster.local", Audiences: []string{"agentidp-gateway"}, JWKSURL: relay},
		{Issuer: "https://localhost:8091/dex", Audiences: []string{"agentidp-gateway"}, JWKSURL: "http://dex.agentidp-system.svc.cluster.local:5556/dex/keys"},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("providers = %v, %v", got, err)
	}

	for name, tc := range map[string]struct {
		env    map[string]string
		issuer func() (string, error)
		want   string
	}{
		"no issuer":        {map[string]string{"GATEWAY_INBOUND_AUTH": "jwt"}, issuer, "no issuer"},
		"unknown mode":     {map[string]string{"GATEWAY_INBOUND_AUTH": "oauth"}, issuer, `"oauth"`},
		"undiscoverable":   {map[string]string{"GATEWAY_INBOUND_AUTH": "jwt", "GATEWAY_AUTH_KUBERNETES_JWKS_URL": relay}, func() (string, error) { return "", errors.New("forbidden") }, "forbidden"},
		"keyless provider": {map[string]string{"GATEWAY_INBOUND_AUTH": "jwt", "GATEWAY_AUTH_PROVIDERS": `[{"issuer":"x","audiences":["a"]}]`}, issuer, "JWKS URL"},
		"bad JSON":         {map[string]string{"GATEWAY_INBOUND_AUTH": "jwt", "GATEWAY_AUTH_PROVIDERS": `{`}, issuer, "GATEWAY_AUTH_PROVIDERS"},
	} {
		if _, err := InboundAuthProviders(env(tc.env), tc.issuer); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to mention %q", name, err, tc.want)
		}
	}
}
