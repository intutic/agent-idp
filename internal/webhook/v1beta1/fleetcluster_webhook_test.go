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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

var _ = Describe("FleetCluster Webhook", func() {
	record := func(tenant string) *platformv1beta1.FleetCluster {
		name := uniqueName("spoke")
		return &platformv1beta1.FleetCluster{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: platformv1beta1.FleetClusterSpec{
				Backend:      platformv1beta1.FleetClusterBackend{OCM: &platformv1beta1.FleetClusterOCM{ManagedCluster: name}},
				Jurisdiction: "EU",
				Tenant:       tenant,
			},
		}
	}

	It("denies a reservation for a Tenant that does not exist", func() {
		err := k8sClient.Create(ctx, record("no-such-tenant"))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(`Tenant "no-such-tenant" does not exist`))
	})

	It("admits a reservation for an existing Tenant, and an unreserved record", func() {
		tenant := &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: uniqueName("tenant")}}
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
		DeferCleanup(func() { deleteAndWait(tenant) })
		for _, fc := range []*platformv1beta1.FleetCluster{record(tenant.Name), record("")} {
			Expect(k8sClient.Create(ctx, fc)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(fc) })
		}
	})

	It("lets a record whose Tenant was deleted be cordoned, but not reserved for another missing one", func() {
		tenant := &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: uniqueName("tenant")}}
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
		fc := record(tenant.Name)
		Expect(k8sClient.Create(ctx, fc)).To(Succeed())
		DeferCleanup(func() { deleteAndWait(fc) })
		deleteAndWait(tenant)

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(fc), fc)).To(Succeed())
		fc.Spec.Cordoned = true
		Expect(k8sClient.Update(ctx, fc)).To(Succeed(), "an unchanged reservation is not re-checked")

		fc.Spec.Tenant = "another-missing-tenant"
		Expect(k8sClient.Update(ctx, fc)).NotTo(Succeed())
	})
})
