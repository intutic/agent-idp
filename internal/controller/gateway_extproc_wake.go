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
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// Stamp throttles for AnnotationLastActivity on a ManagedAgent: about once a minute while it
// serves (the same cadence as the session router's stamp), and every request beyond 15 s
// while it is hibernated, so the first request after a pause is the resume signal.
const (
	agentActivityStampInterval = time.Minute
	agentResumeStampInterval   = 15 * time.Second
)

// GatewayExtProcWaker is the ext-proc's pkg/gatewayextproc.Waker for agents whose sandbox
// suspends on idle (spec.sandbox.hibernation=Suspend). A POST for such an agent stamps
// platform.agentidp.io/last-activity on the ManagedAgent — the sandbox facet anchors the idle
// deadline on it and resumes a suspended Sandbox once it is newer than the suspension — and
// reports true while the agent's phase is Hibernated (suspended or resuming), so the hook
// answers 503 + Retry-After until the agent is Ready again. Every other agent, or any error,
// is false and stamps nothing: the request goes upstream exactly as before.
type GatewayExtProcWaker struct {
	Client client.Client
}

// Wake implements pkg/gatewayextproc.Waker.
func (w *GatewayExtProcWaker) Wake(ctx context.Context, namespace, name string) bool {
	ma := &platformv1beta1.ManagedAgent{}
	if err := w.Client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, ma); err != nil {
		return false
	}
	if !ma.Spec.Sandbox.SuspendsOnIdle() {
		return false
	}
	hibernated := ma.Status.Phase == platformv1beta1.PhaseHibernated
	throttle := agentActivityStampInterval
	if hibernated {
		throttle = agentResumeStampInterval
	}
	now := time.Now()
	if last, err := time.Parse(time.RFC3339, ma.Annotations[platformv1beta1.AnnotationLastActivity]); err == nil && now.Sub(last) < throttle {
		return hibernated
	}
	patch := fmt.Appendf(nil, `{"metadata":{"annotations":{%q:%q}}}`, platformv1beta1.AnnotationLastActivity, now.UTC().Format(time.RFC3339))
	if err := w.Client.Patch(ctx, ma, client.RawPatch(types.MergePatchType, patch)); err != nil {
		logf.FromContext(ctx).Error(err, "Could not stamp last-activity on ManagedAgent", "agent", namespace+"/"+name)
	}
	return hibernated
}
