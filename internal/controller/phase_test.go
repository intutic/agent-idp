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
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

func mkTime(t time.Time) *metav1.Time {
	mt := metav1.NewTime(t)
	return &mt
}

func TestComputePhase(t *testing.T) {
	now := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
	fresh := ActivityInfo{LastActivity: mkTime(now.Add(-1 * time.Minute))}
	stale := ActivityInfo{LastActivity: mkTime(now.Add(-30 * time.Minute))}

	cases := []struct {
		name        string
		prev        platformv1alpha1.Phase
		deleting    bool
		allReady    bool
		anyFailed   bool
		activity    ActivityInfo
		ttlDeadline *metav1.Time
		want        platformv1alpha1.Phase
	}{
		{"deleting always wins", platformv1alpha1.PhaseReady, true, true, false, fresh, nil, platformv1alpha1.PhaseTerminating},
		{"pending to provisioning while not ready", platformv1alpha1.PhasePending, false, false, false, fresh, nil, platformv1alpha1.PhaseProvisioning},
		{"empty prev to provisioning while not ready", "", false, false, false, fresh, nil, platformv1alpha1.PhaseProvisioning},
		{"provisioning to ready once allReady", platformv1alpha1.PhaseProvisioning, false, true, false, fresh, nil, platformv1alpha1.PhaseReady},
		{"any failure to failed", platformv1alpha1.PhaseProvisioning, false, false, true, fresh, nil, platformv1alpha1.PhaseFailed},
		{"failed recovers to ready once allReady", platformv1alpha1.PhaseFailed, false, true, false, fresh, nil, platformv1alpha1.PhaseReady},
		{"failed stays provisioning while still not ready and not failing", platformv1alpha1.PhaseFailed, false, false, false, fresh, nil, platformv1alpha1.PhaseProvisioning},
		{"ready with fresh activity stays ready", platformv1alpha1.PhaseReady, false, true, false, fresh, nil, platformv1alpha1.PhaseReady},
		{"ready with stale activity goes idle", platformv1alpha1.PhaseReady, false, true, false, stale, nil, platformv1alpha1.PhaseIdle},
		{"idle with fresh activity returns to ready", platformv1alpha1.PhaseIdle, false, true, false, fresh, nil, platformv1alpha1.PhaseReady},
		{"idle stays idle before ttl deadline", platformv1alpha1.PhaseIdle, false, true, false, stale, mkTime(now.Add(time.Hour)), platformv1alpha1.PhaseIdle},
		{"idle hibernates past ttl deadline", platformv1alpha1.PhaseIdle, false, true, false, stale, mkTime(now.Add(-time.Minute)), platformv1alpha1.PhaseHibernated},
		{"hibernated with fresh activity wakes to ready", platformv1alpha1.PhaseHibernated, false, true, false, fresh, nil, platformv1alpha1.PhaseReady},
		{"hibernated stays hibernated while idle", platformv1alpha1.PhaseHibernated, false, true, false, stale, nil, platformv1alpha1.PhaseHibernated},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := computePhase(tc.prev, tc.deleting, tc.allReady, tc.anyFailed, tc.activity, tc.ttlDeadline, now)
			if got != tc.want {
				t.Fatalf("computePhase() = %q, want %q", got, tc.want)
			}
		})
	}
}
