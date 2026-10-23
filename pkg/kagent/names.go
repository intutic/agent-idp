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

package kagent

import platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"

// AgentName is the name of the kagent Agent (and its AgentTemplate and Harness) generated for
// ma: ma's own name.
func AgentName(ma *platformv1beta1.ManagedAgent) string {
	return ma.Name
}
