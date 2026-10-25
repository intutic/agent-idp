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

package v1beta1

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/connector"
)

// SetupRuntimeConnectorWebhookWithManager registers the webhook for RuntimeConnector in the
// manager.
func SetupRuntimeConnectorWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &platformv1beta1.RuntimeConnector{}).
		WithValidator(&RuntimeConnectorCustomValidator{Client: mgr.GetAPIReader()}).
		Complete()
}

// +kubebuilder:webhook:path=/validate-platform-agentidp-io-v1beta1-runtimeconnector,mutating=false,failurePolicy=fail,sideEffects=None,groups=platform.agentidp.io,resources=runtimeconnectors,verbs=create;update,versions=v1beta1,name=vruntimeconnector-v1beta1.kb.io,admissionReviewVersions=v1

// RuntimeConnectorCustomValidator refuses a runtime whose agent cannot serve it
// (connector.AgentProblem: no session per conversation, or a harness that does not run turns as
// tasks), at admission rather than as a Ready condition later. An agent that does not exist yet
// is a warning: it may be created next, and the connector waits for it (AgentNotFound).
type RuntimeConnectorCustomValidator struct {
	Client client.Reader
}

func (v *RuntimeConnectorCustomValidator) ValidateCreate(ctx context.Context, obj *platformv1beta1.RuntimeConnector) (admission.Warnings, error) {
	return v.validate(ctx, obj)
}

func (v *RuntimeConnectorCustomValidator) ValidateUpdate(ctx context.Context, _, newObj *platformv1beta1.RuntimeConnector) (admission.Warnings, error) {
	return v.validate(ctx, newObj)
}

func (v *RuntimeConnectorCustomValidator) ValidateDelete(context.Context, *platformv1beta1.RuntimeConnector) (admission.Warnings, error) {
	return nil, nil
}

func (v *RuntimeConnectorCustomValidator) validate(ctx context.Context, rc *platformv1beta1.RuntimeConnector) (admission.Warnings, error) {
	var warnings admission.Warnings
	for _, rt := range rc.Spec.Runtimes {
		ma := &platformv1beta1.ManagedAgent{}
		if err := v.Client.Get(ctx, client.ObjectKey{Namespace: rc.Namespace, Name: rt.AgentRef}, ma); err != nil {
			if apierrors.IsNotFound(err) {
				warnings = append(warnings, fmt.Sprintf("runtime %q: ManagedAgent %s does not exist yet", rt.Name, rt.AgentRef))
				continue
			}
			return nil, err
		}
		problem, err := connector.AgentProblem(ctx, v.Client, ma)
		if err != nil {
			return nil, err
		}
		if problem != "" {
			return warnings, denyf("runtime %q: %s", rt.Name, problem)
		}
	}
	return warnings, nil
}
