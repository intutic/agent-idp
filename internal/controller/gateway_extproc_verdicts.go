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
//
// TrustedIssuers names further issuers whose service accounts may decide too (another cluster's
// workload calling this platform; empty by default). Such a caller is NOT a service account of
// this cluster, so it never takes that identity: it is "oidc:" plus its subject, the name the
// platform API gives an OIDC user, with no service-account groups, and RBAC has to bind that
// name explicitly (a RoleBinding to User oidc:system:serviceaccount:<ns>:<name>). A local
// service account of the same name is a different identity and gains nothing from this.
type GatewayExtProcApprovalDecider struct {
	Client client.Client
	// Issuer answers the cluster's service-account token issuer.
	Issuer func(ctx context.Context) (string, error)
	// TrustedIssuers are other issuers whose service-account subjects may decide approvals, as
	// "oidc:<subject>". The gateway has already verified the token against its inbound-auth providers.
	TrustedIssuers []string
}

const serviceAccountPrefix = "system:serviceaccount:"

// ExternalApproverPrefix prefixes the subject of a trusted-issuer caller (the platform API's
// default OIDC username prefix). internal/webhook/v1beta1 repeats it to accept the decision.
const ExternalApproverPrefix = "oidc:"

// approver names who decides: the caller's Kubernetes identity (and its groups) when it is a
// service account of this cluster, "oidc:<subject>" with no groups when it is one of a trusted
// issuer, and an error for anyone else.
func (d *GatewayExtProcApprovalDecider) approver(ctx context.Context, caller gatewayextproc.Caller) (string, []string, error) {
	if !strings.HasPrefix(caller.Subject, serviceAccountPrefix) {
		return "", nil, errors.New("a verdict on a task needs a caller that is a service account of this cluster; people decide through the platform API (DecideApproval) or the console")
	}
	issuer, err := d.Issuer(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("the cluster's service-account issuer is unknown: %w", err)
	}
	if caller.Issuer == issuer {
		saNamespace, _, _ := strings.Cut(strings.TrimPrefix(caller.Subject, serviceAccountPrefix), ":")
		return caller.Subject, []string{"system:serviceaccounts", "system:serviceaccounts:" + saNamespace, "system:authenticated"}, nil
	}
	for _, trusted := range d.TrustedIssuers {
		if trusted != "" && caller.Issuer == trusted {
			return ExternalApproverPrefix + caller.Subject, []string{"system:authenticated"}, nil
		}
	}
	return "", nil, errors.New("a verdict on a task needs a caller that is a service account of this cluster; people decide through the platform API (DecideApproval) or the console")
}

// Decide implements gatewayextproc.Verdicts.
func (d *GatewayExtProcApprovalDecider) Decide(ctx context.Context, caller gatewayextproc.Caller, namespace, agent string, v gatewayextproc.Verdict) error {
	by, groups, err := d.approver(ctx, caller)
	if err != nil {
		return err
	}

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
		User:   by,
		Groups: groups,
		ResourceAttributes: &authorizationv1.ResourceAttributes{
			Namespace: ar.Namespace, Verb: "update", Group: platformv1beta1.GroupVersion.Group,
			Resource: "approvalrequests", Subresource: "status", Name: ar.Name,
		},
	}}
	if err := d.Client.Create(ctx, review); err != nil {
		return fmt.Errorf("checking the caller's rights: %w", err)
	}
	if !review.Status.Allowed {
		return fmt.Errorf("%s may not decide approvals in %s (it needs update on approvalrequests/status)", by, ar.Namespace)
	}
	for range 3 {
		if ar.Status.Phase != platformv1beta1.ApprovalPhasePending {
			return fmt.Errorf("ApprovalRequest %s/%s is %s, not Pending", ar.Namespace, ar.Name, ar.Status.Phase)
		}
		for _, prior := range ar.Status.Decisions {
			if prior.By == by {
				return fmt.Errorf("%s has already decided ApprovalRequest %s/%s", by, ar.Namespace, ar.Name)
			}
		}
		ar.Status.Decisions = append(ar.Status.Decisions, platformv1beta1.ApprovalDecision{
			By: by, Verdict: v.Verdict, DecidedAt: metav1.NewTime(time.Now()), Comment: v.Comment,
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
