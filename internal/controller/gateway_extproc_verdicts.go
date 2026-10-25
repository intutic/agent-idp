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
	"errors"
	"fmt"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/gatewayextproc"
)

// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create

// GatewayExtProcApprovalDecider is the ext-proc's gatewayextproc.Verdicts: a caller that sends
// a verdict on its task decides the ApprovalRequest the task waits on, exactly as if it had
// called DecideApproval, provided Kubernetes lets it update approvalrequests/status there (a
// SubjectAccessReview as the caller). The caller must be a service account of this cluster
// (Issuer, the cluster's service-account issuer): only its Kubernetes identity is known from
// the token the gateway verified. People decide through the platform API or the console.
type GatewayExtProcApprovalDecider struct {
	Client client.Client
	// Issuer answers the cluster's service-account token issuer.
	Issuer func(ctx context.Context) (string, error)
}

const serviceAccountPrefix = "system:serviceaccount:"

// Decide implements gatewayextproc.Verdicts.
func (d *GatewayExtProcApprovalDecider) Decide(ctx context.Context, caller gatewayextproc.Caller, namespace, agent string, v gatewayextproc.Verdict) error {
	issuer, err := d.Issuer(ctx)
	if err != nil {
		return fmt.Errorf("the cluster's service-account issuer is unknown: %w", err)
	}
	if caller.Issuer != issuer || !strings.HasPrefix(caller.Subject, serviceAccountPrefix) {
		return errors.New("a verdict on a task needs a caller that is a service account of this cluster; people decide through the platform API (DecideApproval) or the console")
	}
	saNamespace, _, _ := strings.Cut(strings.TrimPrefix(caller.Subject, serviceAccountPrefix), ":")

	ar := &platformv1beta1.ApprovalRequest{}
	if err := d.Client.Get(ctx, client.ObjectKey{Namespace: v.Namespace, Name: v.Name}, ar); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("ApprovalRequest %s/%s not found", v.Namespace, v.Name)
		}
		return err
	}
	if ar.Namespace != namespace || ar.Spec.AgentRef != agent {
		return fmt.Errorf("ApprovalRequest %s/%s is not one of agent %s/%s's", v.Namespace, v.Name, namespace, agent)
	}
	review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
		User:   caller.Subject,
		Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + saNamespace, "system:authenticated"},
		ResourceAttributes: &authorizationv1.ResourceAttributes{
			Namespace: ar.Namespace, Verb: "update", Group: platformv1beta1.GroupVersion.Group,
			Resource: "approvalrequests", Subresource: "status", Name: ar.Name,
		},
	}}
	if err := d.Client.Create(ctx, review); err != nil {
		return fmt.Errorf("checking the caller's rights: %w", err)
	}
	if !review.Status.Allowed {
		return fmt.Errorf("%s may not decide approvals in %s (it needs update on approvalrequests/status)", caller.Subject, ar.Namespace)
	}
	for range 3 {
		if ar.Status.Phase != platformv1beta1.ApprovalPhasePending {
			return fmt.Errorf("ApprovalRequest %s/%s is %s, not Pending", ar.Namespace, ar.Name, ar.Status.Phase)
		}
		for _, prior := range ar.Status.Decisions {
			if prior.By == caller.Subject {
				return fmt.Errorf("%s has already decided ApprovalRequest %s/%s", caller.Subject, ar.Namespace, ar.Name)
			}
		}
		ar.Status.Decisions = append(ar.Status.Decisions, platformv1beta1.ApprovalDecision{
			By: caller.Subject, Verdict: v.Verdict, DecidedAt: metav1.NewTime(time.Now()), Comment: v.Comment,
		})
		err = d.Client.Status().Update(ctx, ar)
		if !apierrors.IsConflict(err) {
			return err
		}
		if err := d.Client.Get(ctx, client.ObjectKeyFromObject(ar), ar); err != nil {
			return err
		}
	}
	return err
}
