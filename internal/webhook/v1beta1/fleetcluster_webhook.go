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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// SetupFleetClusterWebhookWithManager registers the webhook for FleetCluster in the manager.
func SetupFleetClusterWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &platformv1beta1.FleetCluster{}).
		WithValidator(&FleetClusterCustomValidator{Client: mgr.GetAPIReader()}).
		Complete()
}

// +kubebuilder:webhook:path=/validate-platform-agentidp-io-v1beta1-fleetcluster,mutating=false,failurePolicy=fail,sideEffects=None,groups=platform.agentidp.io,resources=fleetclusters,verbs=create;update,versions=v1beta1,name=vfleetcluster-v1beta1.kb.io,admissionReviewVersions=v1

// FleetClusterCustomValidator denies a FleetCluster that reserves the cluster for a Tenant that
// does not exist. The backend's immutability and the reserved label keys are CEL rules on the
// CRD. A Tenant deleted after its clusters were reserved is the reconciler's to report
// (Ready=False/TenantNotFound): admission sees only the record's own writes.
type FleetClusterCustomValidator struct {
	// Client is an uncached reader, as MemoryBindingCustomValidator's is: a Tenant created just
	// before its reserved cluster must resolve.
	Client client.Reader
}

func (v *FleetClusterCustomValidator) ValidateCreate(ctx context.Context, fc *platformv1beta1.FleetCluster) (admission.Warnings, error) {
	return nil, v.validateTenant(ctx, fc)
}

// ValidateUpdate checks the reservation only when it changes, so a record whose tenant was
// deleted can still be cordoned, relabelled or released.
func (v *FleetClusterCustomValidator) ValidateUpdate(ctx context.Context, oldFC, fc *platformv1beta1.FleetCluster) (admission.Warnings, error) {
	if !fc.DeletionTimestamp.IsZero() || fc.Spec.Tenant == oldFC.Spec.Tenant {
		return nil, nil
	}
	return nil, v.validateTenant(ctx, fc)
}

func (v *FleetClusterCustomValidator) ValidateDelete(context.Context, *platformv1beta1.FleetCluster) (admission.Warnings, error) {
	return nil, nil
}

func (v *FleetClusterCustomValidator) validateTenant(ctx context.Context, fc *platformv1beta1.FleetCluster) error {
	if fc.Spec.Tenant == "" {
		return nil
	}
	err := v.Client.Get(ctx, client.ObjectKey{Name: fc.Spec.Tenant}, &platformv1beta1.Tenant{})
	switch {
	case apierrors.IsNotFound(err):
		return denyf("spec.tenant: Tenant %q does not exist; create it before reserving clusters for it", fc.Spec.Tenant)
	case err != nil:
		return denyf("resolving spec.tenant %q: %v", fc.Spec.Tenant, err)
	}
	return nil
}
