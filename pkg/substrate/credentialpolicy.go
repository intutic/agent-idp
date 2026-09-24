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

package substrate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"
)

// CredentialPolicyConfigMap, CredentialPolicyKey and CredentialProviderDeployment locate
// Substrate's credential-provider namespace policy, rendered by the substrate Helm chart from
// credentialProvider.namespacePolicies (hack/kind/install-kagent-v1.sh) and mounted into the
// k8s-credential-provider Deployment as --namespace-policy-file. Verified live 2026-09-24: the key
// holds `policies: [{"allowedNamespaces":["ns"],"atespace":"ns"}, …]` (a JSON list inside YAML), and
// the pod template carries a checksum/namespace-policy annotation, so a Helm upgrade restarts it.
const (
	CredentialPolicyConfigMap    = "k8s-credential-provider-namespace-policy"
	CredentialPolicyKey          = "namespace-policy.yaml"
	CredentialProviderDeployment = "k8s-credential-provider"
)

// NamespacePolicy is one atespace's credential-provider entry.
type NamespacePolicy struct {
	Atespace          string   `json:"atespace"`
	AllowedNamespaces []string `json:"allowedNamespaces"`
}

// CredentialPolicy is the file's shape.
type CredentialPolicy struct {
	Policies []NamespacePolicy `json:"policies"`
}

// ParseCredentialPolicy reads the ConfigMap key's content.
func ParseCredentialPolicy(raw string) (*CredentialPolicy, error) {
	p := &CredentialPolicy{}
	if strings.TrimSpace(raw) == "" {
		return p, nil
	}
	if err := yaml.Unmarshal([]byte(raw), p); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", CredentialPolicyKey, err)
	}
	return p, nil
}

// Ensure admits namespace as its own atespace (idempotent) and reports whether anything changed.
func (p *CredentialPolicy) Ensure(namespace string) bool {
	for i := range p.Policies {
		if p.Policies[i].Atespace == namespace {
			if slices.Contains(p.Policies[i].AllowedNamespaces, namespace) {
				return false
			}
			p.Policies[i].AllowedNamespaces = append(p.Policies[i].AllowedNamespaces, namespace)
			return true
		}
	}
	p.Policies = append(p.Policies, NamespacePolicy{Atespace: namespace, AllowedNamespaces: []string{namespace}})
	return true
}

// Remove drops namespace's atespace entry (idempotent) and reports whether anything changed.
func (p *CredentialPolicy) Remove(namespace string) bool {
	before := len(p.Policies)
	p.Policies = slices.DeleteFunc(p.Policies, func(np NamespacePolicy) bool { return np.Atespace == namespace })
	return len(p.Policies) != before
}

// Marshal renders the file in the chart's own shape (`policies:` followed by a JSON list), sorted
// by atespace so the operator and Helm converge on the same bytes for the same set.
func (p *CredentialPolicy) Marshal() string {
	sorted := slices.Clone(p.Policies)
	slices.SortFunc(sorted, func(a, b NamespacePolicy) int { return strings.Compare(a.Atespace, b.Atespace) })
	parts := make([]string, 0, len(sorted))
	for _, np := range sorted {
		b, _ := json.Marshal(np)
		parts = append(parts, string(b))
	}
	return "policies: [" + strings.Join(parts, ",") + "]\n"
}

// Hash is a short fingerprint of the rendered file, pinned on the provider's pod template.
func Hash(rendered string) string {
	sum := sha256.Sum256([]byte(rendered))
	return hex.EncodeToString(sum[:8])
}
