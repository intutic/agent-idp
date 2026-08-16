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

package v1alpha1

import (
	"context"

	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

// nolint:unused
// log is for logging in this package.
var managedagentlog = logf.Log.WithName("managedagent-resource")

// SetupManagedAgentWebhookWithManager registers the webhook for ManagedAgent in the manager.
func SetupManagedAgentWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &platformv1alpha1.ManagedAgent{}).
		WithValidator(&ManagedAgentCustomValidator{}).
		WithDefaulter(&ManagedAgentCustomDefaulter{}).
		Complete()
}

// TODO(user): EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!

// +kubebuilder:webhook:path=/mutate-platform-agentidp-io-v1alpha1-managedagent,mutating=true,failurePolicy=fail,sideEffects=None,groups=platform.agentidp.io,resources=managedagents,verbs=create;update,versions=v1alpha1,name=mmanagedagent-v1alpha1.kb.io,admissionReviewVersions=v1

// ManagedAgentCustomDefaulter struct is responsible for setting default values on the custom resource of the
// Kind ManagedAgent when those are created or updated.
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as it is used only for temporary operations and does not need to be deeply copied.
type ManagedAgentCustomDefaulter struct {
	// TODO(user): Add more fields as needed for defaulting
}

// Default implements webhook.CustomDefaulter so a webhook will be registered for the Kind ManagedAgent.
func (d *ManagedAgentCustomDefaulter) Default(_ context.Context, obj *platformv1alpha1.ManagedAgent) error {
	managedagentlog.Info("Defaulting for ManagedAgent", "name", obj.GetName())

	// TODO(user): fill in your defaulting logic.

	return nil
}

// TODO(user): change verbs to "verbs=create;update;delete" if you want to enable deletion validation.
// NOTE: If you want to customise the 'path', use the flags '--defaulting-path' or '--validation-path'.
// +kubebuilder:webhook:path=/validate-platform-agentidp-io-v1alpha1-managedagent,mutating=false,failurePolicy=fail,sideEffects=None,groups=platform.agentidp.io,resources=managedagents,verbs=create;update,versions=v1alpha1,name=vmanagedagent-v1alpha1.kb.io,admissionReviewVersions=v1

// ManagedAgentCustomValidator struct is responsible for validating the ManagedAgent resource
// when it is created, updated, or deleted.
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as this struct is used only for temporary operations and does not need to be deeply copied.
type ManagedAgentCustomValidator struct {
	// TODO(user): Add more fields as needed for validation
}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type ManagedAgent.
func (v *ManagedAgentCustomValidator) ValidateCreate(_ context.Context, obj *platformv1alpha1.ManagedAgent) (admission.Warnings, error) {
	managedagentlog.Info("Validation for ManagedAgent upon creation", "name", obj.GetName())

	// TODO(user): fill in your validation logic upon object creation.

	return nil, nil
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type ManagedAgent.
func (v *ManagedAgentCustomValidator) ValidateUpdate(_ context.Context, oldObj, newObj *platformv1alpha1.ManagedAgent) (admission.Warnings, error) {
	managedagentlog.Info("Validation for ManagedAgent upon update", "name", newObj.GetName())

	// TODO(user): fill in your validation logic upon object update.

	return nil, nil
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type ManagedAgent.
func (v *ManagedAgentCustomValidator) ValidateDelete(_ context.Context, obj *platformv1alpha1.ManagedAgent) (admission.Warnings, error) {
	managedagentlog.Info("Validation for ManagedAgent upon deletion", "name", obj.GetName())

	// TODO(user): fill in your validation logic upon object deletion.

	return nil, nil
}
