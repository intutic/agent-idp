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
	"encoding/json"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/metering"
	"github.com/intutic/agent-idp/pkg/netpolicy"
	"github.com/intutic/agent-idp/pkg/sandboxclass"
	"github.com/intutic/agent-idp/pkg/sandboxserver"
)

// M63: the external path, with the test-only provider in test/crds/external/sandbox-provider-test.yaml.
// The tests play its controller (a Deployment's status) and its sandboxes' status.
var _ = Describe("External SandboxClasses (M63)", func() {
	const group = "test.sandbox.agentidp.io"
	templateGVK := schema.GroupVersionKind{Group: group, Version: "v1alpha1", Kind: "TestSandboxTemplate"}
	sandboxGVK := schema.GroupVersionKind{Group: group, Version: "v1alpha1", Kind: "TestSandbox"}

	newClass := func(kind, template string) *platformv1beta1.SandboxClass {
		class := &platformv1beta1.SandboxClass{ObjectMeta: metav1.ObjectMeta{Name: "ext-" + randSuffix()},
			Spec: platformv1beta1.SandboxClassSpec{Provider: platformv1beta1.SandboxProviderExternal,
				External: &platformv1beta1.SandboxClassExternal{ControllerName: "test.sandbox.agentidp.io",
					TemplateRef: platformv1beta1.SandboxTemplateRef{APIGroup: group, Kind: kind, Name: template}}}}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
		return class
	}
	checkClass := func(class *platformv1beta1.SandboxClass) *metav1.Condition {
		r := &SandboxClassReconciler{Client: k8sClient, Reader: k8sClient, Mapper: k8sClient.RESTMapper()}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(class)})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(class), class)).To(Succeed())
		return apimeta.FindStatusCondition(class.Status.Conditions, sandboxclass.ConditionReady)
	}
	// provider makes the template and the provider's controller Deployment, Available when up.
	provider := func(template string, up bool) {
		tmpl := &unstructured.Unstructured{}
		tmpl.SetGroupVersionKind(templateGVK)
		tmpl.SetName(template)
		Expect(unstructured.SetNestedMap(tmpl.Object, map[string]any{"disk": "ubuntu-24.04", "cpu": int64(2)}, "spec", "template", "spec")).To(Succeed())
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, tmpl))).To(Succeed())
		_ = k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test-provider-system"}})
		dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "test-provider", Namespace: "test-provider-system"},
			Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "p"}},
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "p"}},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "p", Image: "reg/test-provider:v0.1.0"}}}}}}
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), dep); err != nil {
			Expect(k8sClient.Create(ctx, dep)).To(Succeed())
		}
		st := corev1.ConditionFalse
		if up {
			st = corev1.ConditionTrue
		}
		dep.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: st}}
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
	}

	It("is Ready when the provider's kinds carry the contract, its template exists and its controller is Available", func() {
		plain := newClass("PlainSandboxTemplate", "x")
		Expect(checkClass(plain).Reason).To(Equal(sandboxclass.ReasonContractMissing), "a CRD without the contract label")
		missing := newClass("NoSuchSandboxTemplate", "x")
		Expect(checkClass(missing).Reason).To(Equal(sandboxclass.ReasonProviderNotInstalled))

		name := "tmpl-" + randSuffix()
		class := newClass("TestSandboxTemplate", name)
		Expect(checkClass(class).Reason).To(Equal(sandboxclass.ReasonTemplateMissing))
		provider(name, false)
		Expect(checkClass(class).Reason).To(Equal(sandboxclass.ReasonControllerUnavailable))
		provider(name, true)
		c := checkClass(class)
		Expect(c.Status).To(Equal(metav1.ConditionTrue), c.Message)

		By("an agent cannot name it")
		ma := &platformv1beta1.ManagedAgent{Spec: platformv1beta1.ManagedAgentSpec{Sandbox: platformv1beta1.SandboxSpec{ClassName: class.Name}}}
		Expect(sandboxclass.Fits(class, ma)).To(HaveField("Reason", sandboxclass.ReasonProviderMismatch))

		By("the inventory lists it as a provider")
		// The one inventory is a singleton the PlatformInventoryReconciler specs create too: make it
		// only when absent, and remove it after only if this spec made it.
		inv := &platformv1beta1.PlatformInventory{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
		if err := k8sClient.Create(ctx, inv); err == nil {
			DeferCleanup(func() {
				_ = k8sClient.Delete(ctx, &platformv1beta1.PlatformInventory{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}})
			})
		} else {
			Expect(client.IgnoreAlreadyExists(err)).To(Succeed())
		}
		ir := &PlatformInventoryReconciler{Client: k8sClient, Mapper: k8sClient.RESTMapper()}
		_, err := ir.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "cluster"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "cluster"}, inv)).To(Succeed())
		var got *platformv1beta1.InventoryComponent
		for i := range inv.Status.Providers {
			if inv.Status.Providers[i].Name == class.Name {
				got = &inv.Status.Providers[i]
			}
		}
		Expect(got).NotTo(BeNil())
		Expect(got.API).To(Equal(group + "/v1alpha1, TestSandbox"))
		Expect(got.APIServed).To(BeTrue())
		Expect(got.Controller).To(Equal("test-provider-system/test-provider"))
		Expect(got.Ready).To(BeTrue())
		Expect(got.Version).To(Equal("v0.1.0"))
	})

	It("runs a Native service's sandboxes as the provider's objects: the server's settings and Role, counting and metering", func() {
		name := "tmpl-" + randSuffix()
		provider(name, true)
		class := newClass("TestSandboxTemplate", name)
		Expect(checkClass(class).Status).To(Equal(metav1.ConditionTrue))

		ns := "ext-svc-" + randSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		r := &SandboxServiceReconciler{Client: k8sClient, Applier: NewApplier(k8sClient, k8sClient.Scheme()), Image: "reg/sandbox-server:test",
			ExecImage: "reg/sandbox-exec:test", SubstrateExecImage: "reg/sandbox-exec@sha256:" + sha64("a"), Mapper: k8sClient.RESTMapper(),
			APIServerEgress: netpolicy.APIServerEgress{Mode: "cidr", CIDRs: []string{"172.18.0.2/32"}, Port: 6443}}
		svc := func(name string, flavor platformv1beta1.SandboxServiceFlavor) *platformv1beta1.SandboxService {
			ss := &platformv1beta1.SandboxService{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
				Spec: platformv1beta1.SandboxServiceSpec{Flavor: flavor, Callers: []string{ns}, ClassName: class.Name, TenantRef: "acme-co",
					Image: "ubuntu-24.04"}}
			if flavor == platformv1beta1.SandboxServiceFlavorNative {
				ss.Spec.Native = &platformv1beta1.SandboxServiceNative{}
				ss.Spec.Auth = &platformv1beta1.SandboxServiceAuth{ServiceAccounts: []platformv1beta1.SandboxServiceAccount{{Namespace: ns, Name: "c"}}}
			} else {
				ss.Spec.TrueForge = platformv1beta1.SandboxServiceTrueForge{TenantName: "acme"}
			}
			Expect(k8sClient.Create(ctx, ss)).To(Succeed())
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ss)})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), ss)).To(Succeed())
			return ss
		}
		tf := svc("tf", platformv1beta1.SandboxServiceFlavorTrueForge)
		c := apimeta.FindStatusCondition(tf.Status.Conditions, "Ready")
		Expect(c.Reason).To(Equal(reasonSandboxServiceInvalid))
		Expect(c.Message).To(ContainSubstring("Native services only"))

		ss := svc("vm", platformv1beta1.SandboxServiceFlavorNative)
		c = apimeta.FindStatusCondition(ss.Status.Conditions, "Ready")
		Expect(c.Reason).To(Equal(reasonSandboxServiceStarting), c.Message)

		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: sandboxserver.ServerName("vm")}, dep)).To(Succeed())
		env := map[string]string{}
		for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
			env[e.Name] = e.Value
		}
		Expect(env).NotTo(HaveKey("SANDBOX_WARM_POOL"))
		var cfg sandboxserver.ExternalConfig
		Expect(json.Unmarshal([]byte(env["SANDBOX_EXTERNAL"]), &cfg)).To(Succeed())
		Expect(cfg.APIVersion).To(Equal(group + "/v1alpha1"))
		Expect(cfg.Kind).To(Equal("TestSandbox"))
		Expect(cfg.Spec).To(HaveKeyWithValue("disk", "ubuntu-24.04"))
		Expect(cfg.ExecImage).To(HavePrefix("reg/sandbox-exec@sha256:"), "the digest-pinned daemon, which a provider pulls itself")
		Expect(cfg.TokenSecretName).To(Equal(sandboxserver.TokenSecretName("vm")))
		Expect(cfg.PodLabels).To(HaveKeyWithValue(sandboxserver.LabelSandboxService, "vm"))
		Expect(cfg.User).To(Equal(string(platformv1beta1.SandboxUserNonRoot)))

		role := &rbacv1.Role{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: sandboxserver.ServerName("vm")}, role)).To(Succeed())
		Expect(role.Rules).To(ConsistOf(rbacv1.PolicyRule{APIGroups: []string{group}, Resources: []string{"testsandboxes"},
			Verbs: []string{"get", "list", "create", "patch", "delete"}}))
		tmpl := &unstructured.Unstructured{}
		tmpl.SetGroupVersionKind(schema.GroupVersionKind{Group: "agents.x-k8s.io", Version: "v1alpha1", Kind: "SandboxTemplate"})
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: sandboxserver.PoolName("vm")}, tmpl)).NotTo(Succeed(),
			"no SandboxTemplate: the provider makes the machines")

		By("counting the provider's objects and metering the ready ones")
		for i, ready := range []bool{true, false} {
			sb := &unstructured.Unstructured{}
			sb.SetGroupVersionKind(sandboxGVK)
			sb.SetNamespace(ns)
			sb.SetName(fmtName("nsbx-", i))
			sb.SetLabels(map[string]string{sandboxserver.LabelNativeSandbox: "vm"})
			Expect(k8sClient.Create(ctx, sb)).To(Succeed())
			Expect(unstructured.SetNestedField(sb.Object, ready, "status", "ready")).To(Succeed())
			Expect(k8sClient.Status().Update(ctx, sb)).To(Succeed())
		}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ss)})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), ss)).To(Succeed())
		Expect(ss.Status.ActiveSandboxes).To(Equal(int32(2)))

		sink := &recordingInserter{}
		clock := time.Date(2026, 11, 15, 18, 30, 12, 0, time.UTC)
		_, err = (&SandboxMeter{Client: k8sClient, Store: sink, Mapper: k8sClient.RESTMapper(), Now: func() time.Time { return clock }}).EmitOnce(ctx)
		Expect(err).NotTo(HaveOccurred())
		var mine []metering.UsageEvent
		for _, e := range sink.events {
			if e.Agent == SandboxServiceMeterAgent(ns, "vm") {
				mine = append(mine, e)
			}
		}
		Expect(mine).To(HaveLen(1), "the ready sandbox, not the one still starting")
		Expect(mine[0].Session).To(Equal("nsbx-0"))
		Expect(mine[0].Tenant).To(Equal("acme-co"))
	})
})

func fmtName(prefix string, i int) string { return prefix + string(rune('0'+i)) }

func sha64(c string) string {
	out := ""
	for range 64 {
		out += c
	}
	return out
}
