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

package intuticshim

import (
	"fmt"

	"sigs.k8s.io/yaml"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

// DLPAction mirrors GuardrailDLPSpec.Action's enum (redact;block).
type DLPAction string

const (
	DLPActionRedact DLPAction = "redact"
	DLPActionBlock  DLPAction = "block"
)

// Config is guardian's own native configuration format (rendered from a GuardrailPolicy by
// MapPolicy, marshaled to guardian.yaml, and mounted into the sidecar). Deliberately a
// separate type from platformv1alpha1.GuardrailPolicySpec — this is the provider-native
// shape the Provider interface's MapPolicy contract calls for, not a re-export of the CRD
// type, so guardian's on-disk format can evolve independently of the CRD schema.
type Config struct {
	// KillSwitch, when true, makes guardian refuse every request unconditionally — the
	// fastest possible fail-closed lever (flip via ConfigMap + fsnotify reload, no pod
	// restart needed), for an operator responding to an active incident.
	KillSwitch bool `json:"killSwitch"`

	DLP struct {
		Secrets bool      `json:"secrets"`
		Action  DLPAction `json:"action"`
	} `json:"dlp"`

	LoopBurn struct {
		MaxCallsPerMin int32         `json:"maxCallsPerMin"`
		MaxUSDPerRun   float64       `json:"maxUSDPerRun"`
		Action         BreakerAction `json:"action"`
	} `json:"loopBurn"`
}

// MarshalYAML renders cfg as guardian.yaml.
func (c Config) MarshalYAML() ([]byte, error) {
	b, err := yaml.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("marshaling guardian config: %w", err)
	}
	return b, nil
}

// UnmarshalConfig parses guardian.yaml back into a Config — used by cmd/guardian to load
// its mounted config, and by fsnotify-triggered hot reload.
func UnmarshalConfig(data []byte) (Config, error) {
	var c Config
	if err := yaml.Unmarshal(data, &c); err != nil {
		return Config{}, fmt.Errorf("parsing guardian config: %w", err)
	}
	return c, nil
}

// MapPolicy translates a GuardrailPolicy into guardian's native Config — the Provider
// interface's MapPolicy contract for the "intutic" provider.
func MapPolicy(gp platformv1alpha1.GuardrailPolicy) (Config, error) {
	var c Config
	c.DLP.Secrets = gp.Spec.DLP.Secrets
	c.DLP.Action = DLPAction(orDefault(gp.Spec.DLP.Action, string(DLPActionRedact)))
	c.LoopBurn.MaxCallsPerMin = gp.Spec.LoopBurn.MaxToolCallsPerMin
	if gp.Spec.LoopBurn.MaxUSDPerRun != nil {
		c.LoopBurn.MaxUSDPerRun = gp.Spec.LoopBurn.MaxUSDPerRun.AsApproximateFloat64()
	}
	c.LoopBurn.Action = BreakerAction(orDefault(gp.Spec.LoopBurn.Action, string(BreakerActionKill)))
	return c, nil
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
