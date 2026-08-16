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
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	testConditionFalse        = string(metav1.ConditionFalse)
	testConditionTrue         = string(metav1.ConditionTrue)
	testUpgradeInProgressType = "UpgradeInProgress"
	testInitializingMessage   = "RayService is initializing"
)

// TestRayServiceReadyCondition pins the real shape a live KubeRay v1.6.2 RayService's
// status.conditions[] takes (verified against an actual install, Aug 2026) — this
// reconciler originally assumed a status.serviceStatus string field that does not exist
// at all in this KubeRay version, which silently left every RayService-backed ModelPool
// stuck reporting Serving=Unknown forever.
func TestRayServiceReadyCondition(t *testing.T) {
	initializing := []any{
		map[string]any{conditionKeyType: rayServiceReadyConditionType, conditionKeyStatus: testConditionFalse, conditionKeyMessage: testInitializingMessage, "reason": "Initializing"},
		map[string]any{conditionKeyType: testUpgradeInProgressType, conditionKeyStatus: testConditionFalse, conditionKeyMessage: testInitializingMessage},
	}
	status, message := rayServiceReadyCondition(initializing)
	if status != metav1.ConditionFalse {
		t.Fatalf("status = %q, want False", status)
	}
	if message != testInitializingMessage {
		t.Fatalf("message = %q, want %q", message, testInitializingMessage)
	}

	running := []any{
		map[string]any{conditionKeyType: testUpgradeInProgressType, conditionKeyStatus: testConditionFalse},
		map[string]any{conditionKeyType: rayServiceReadyConditionType, conditionKeyStatus: testConditionTrue, conditionKeyMessage: ""},
	}
	status, _ = rayServiceReadyCondition(running)
	if status != metav1.ConditionTrue {
		t.Fatalf("status = %q, want True", status)
	}

	status, message = rayServiceReadyCondition(nil)
	if status != "" || message != "" {
		t.Fatalf("rayServiceReadyCondition(nil) = (%q, %q), want empty strings", status, message)
	}

	noReadyEntry := []any{map[string]any{conditionKeyType: testUpgradeInProgressType, conditionKeyStatus: testConditionFalse}}
	status, _ = rayServiceReadyCondition(noReadyEntry)
	if status != "" {
		t.Fatalf("status = %q, want empty when no Ready-typed entry exists", status)
	}
}
