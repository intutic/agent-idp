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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// Tenants write these kinds, and the operator reads each through one typed cache for the whole
// cluster: a value the API stores but Go cannot decode would stop that cache for everyone.
var _ = Describe("Amounts and times that tenants write", func() {
	object := func(kind, spec string) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{}
		Expect(obj.UnmarshalJSON([]byte(`{"apiVersion":"platform.agentidp.io/v1beta1","kind":"` + kind +
			`","metadata":{"generateName":"decode-"},"spec":` + spec + `}`))).To(Succeed())
		if kind != "Tenant" {
			obj.SetNamespace("default")
		}
		return obj
	}
	const (
		badAmount = `"1e1.5"`
		badTime   = `"2026-01-01t00:00:00z"`
		goodTime  = `"2026-01-01T00:00:00Z"`
	)
	guardrail := func(usd string) string { return `{"loopBurn":{"maxUSDPerRun":` + usd + `}}` }
	approval := func(usd string) string { return `{"match":{"usdThreshold":` + usd + `}}` }
	provider := func(usd string) string { return `{"allowedProviders":["openai"],"maxUSDPerDay":` + usd + `}` }
	tenant := func(usd string) string { return `{"quotas":{"maxUSDPerDay":` + usd + `}}` }
	request := func(usd, expires string) string {
		return `{"policyRef":"p","agentRef":"a","subject":{"kind":"ToolCall","tool":"t","estimatedUSD":` + usd + `},"expiresAt":` + expires + `}`
	}

	DescribeTable("refuses what the operator could not decode",
		func(ctx context.Context, kind, spec string, list client.ObjectList) {
			obj := object(kind, spec)
			err := k8sClient.Create(ctx, obj)
			if err == nil {
				DeferCleanup(func(ctx context.Context) { Expect(k8sClient.Delete(ctx, obj)).To(Succeed()) })
				Expect(k8sClient.List(ctx, list)).To(Succeed(), "stored, and it breaks the typed list")
			}
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got: %v", err)
			Expect(err.Error()).To(Or(ContainSubstring("must be a quantity"), ContainSubstring("must be an RFC 3339 time")))
		},
		Entry("GuardrailPolicy", "GuardrailPolicy", guardrail(badAmount), &platformv1beta1.GuardrailPolicyList{}),
		Entry("ApprovalPolicy", "ApprovalPolicy", approval(badAmount), &platformv1beta1.ApprovalPolicyList{}),
		Entry("ProviderPolicy", "ProviderPolicy", provider(badAmount), &platformv1beta1.ProviderPolicyList{}),
		Entry("Tenant", "Tenant", tenant(badAmount), &platformv1beta1.TenantList{}),
		Entry("ApprovalRequest, its cost", "ApprovalRequest", request(badAmount, goodTime), &platformv1beta1.ApprovalRequestList{}),
		Entry("ApprovalRequest, its expiry", "ApprovalRequest", request("1", badTime), &platformv1beta1.ApprovalRequestList{}),
	)

	DescribeTable("keeps every way to write an amount",
		func(ctx context.Context, usd string) {
			for kind, spec := range map[string]string{
				"GuardrailPolicy": guardrail(usd), "ApprovalPolicy": approval(usd), "ProviderPolicy": provider(usd),
				"Tenant": tenant(usd), "ApprovalRequest": request(usd, goodTime),
			} {
				obj := object(kind, spec)
				Expect(k8sClient.Create(ctx, obj)).To(Succeed(), kind)
				Expect(k8sClient.Delete(ctx, obj)).To(Succeed())
			}
		},
		Entry("a number", `5`), Entry("a fraction", `"0.5"`), Entry("a suffix", `"500m"`), Entry("an exponent", `"1e3"`),
	)

	It("refuses a decision's time that the operator could not decode", func(ctx context.Context) {
		obj := object("ApprovalRequest", request("1", goodTime))
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		DeferCleanup(func(ctx context.Context) { Expect(k8sClient.Delete(ctx, obj)).To(Succeed()) })
		err := k8sClient.Status().Patch(ctx, obj, client.RawPatch("application/merge-patch+json",
			[]byte(`{"status":{"decisions":[{"by":"a","verdict":"Approve","decidedAt":`+badTime+`}]}}`)))
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got: %v", err)
		err = k8sClient.Status().Patch(ctx, obj, client.RawPatch("application/merge-patch+json",
			[]byte(`{"status":{"conditions":[{"type":"Ready","status":"True","reason":"R","message":"","lastTransitionTime":`+badTime+`}]}}`)))
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got: %v", err)
	})
})
