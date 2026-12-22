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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

func TestImageTag(t *testing.T) {
	for image, want := range map[string]string{
		"quay.io/kuberay/operator:v1.7.2":                  "v1.7.2",
		"localhost:5001/sandbox-exec@sha256:abc":           "",
		"cr.agentgateway.dev/agentgateway:v1.7.0@sha256:x": "v1.7.0",
		"postgres": "",
	} {
		if got := imageTag(image); got != want {
			t.Errorf("imageTag(%q) = %q, want %q", image, got, want)
		}
	}
}

var _ = Describe("PlatformInventoryReconciler", func() {
	It("reports each upstream's API and controller, and holds one inventory named cluster", func() {
		Expect(k8sClient.Create(ctx, &platformv1beta1.PlatformInventory{ObjectMeta: metav1.ObjectMeta{Name: "other"}})).
			To(MatchError(ContainSubstring("named cluster")))
		inv := &platformv1beta1.PlatformInventory{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
		Expect(k8sClient.Create(ctx, inv)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, inv) })

		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kuberay-system"}}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, ns))).To(Succeed())
		labels := map[string]string{"app": "kuberay"}
		available := func(namespace, name, image string) {
			dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
				Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: image}}}}}}
			Expect(k8sClient.Create(ctx, dep)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, dep) })
			dep.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue}}
			Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		}
		available("kuberay-system", "kuberay-operator", "quay.io/kuberay/operator:v1.7.2")
		// Red Hat's Kueue operator (Open Data Hub's Kueue, Unmanaged) runs Kueue in its own namespace.
		rh := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "openshift-kueue-operator"}}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, rh))).To(Succeed())
		available("openshift-kueue-operator", "kueue-controller-manager", "registry.redhat.io/kueue/kueue-rhel9@sha256:574c")

		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opencost"}}))).To(Succeed())
		available("opencost", "opencost", "ghcr.io/opencost/opencost:1.122.0@sha256:8e8f")

		r := &PlatformInventoryReconciler{Client: k8sClient, Mapper: k8sClient.RESTMapper()}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(inv)})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(inv), inv)).To(Succeed())
		byName := map[string]platformv1beta1.InventoryComponent{}
		for _, c := range inv.Status.Components {
			byName[c.Name] = c
		}
		Expect(byName).To(HaveLen(len(inventoryComponents)))
		Expect(byName["kuberay"]).To(Equal(platformv1beta1.InventoryComponent{Name: "kuberay", API: "ray.io/v1, RayService", APIServed: true,
			Controller: "kuberay-system/kuberay-operator", Ready: true, Version: "v1.7.2"}))
		Expect(byName["kueue"].Controller).To(Equal("openshift-kueue-operator/kueue-controller-manager"))
		Expect(byName["kueue"].Ready).To(BeTrue())
		// The cost sources serve no Kubernetes API; one not installed is listed all the same.
		Expect(byName["opencost"]).To(Equal(platformv1beta1.InventoryComponent{Name: "opencost", Controller: "opencost/opencost", Ready: true, Version: "1.122.0"}))
		Expect(byName["kubecost"]).To(Equal(platformv1beta1.InventoryComponent{Name: "kubecost", Controller: "kubecost/kubecost-frontend"}))
		// envtest serves no Volcano CRDs and runs no Volcano.
		Expect(byName["volcano"].APIServed).To(BeFalse())
		Expect(byName["volcano"].Ready).To(BeFalse())
		Expect(inv.Status.ObservedTime).NotTo(BeNil())
	})

	It("lists the cluster's GPUs only when asked to", func() {
		inv := &platformv1beta1.PlatformInventory{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
		Expect(k8sClient.Create(ctx, inv)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, inv) })
		create := func(o client.Object, status func()) {
			GinkgoHelper()
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, o, client.GracePeriodSeconds(0)) })
			if status != nil {
				status()
				Expect(k8sClient.Status().Update(ctx, o)).To(Succeed())
			}
		}
		l4 := map[string]string{"cloud.google.com/gke-accelerator": "nvidia-l4"}
		gpus, more, plain := gpuNode("gpu-"+randSuffix(), 4, l4), gpuNode("gpu-"+randSuffix(), 1, l4), gpuNode("plain-"+randSuffix(), 0, nil)
		create(&gpus, func() { gpus.Status.Allocatable = gpuList(4) })
		create(&more, func() { more.Status.Allocatable = gpuList(1) })
		create(&plain, nil)
		for _, p := range []corev1.Pod{gpuPod(testDefaultNamespace, "gpu-"+randSuffix(), gpus.Name, 1), gpuPod(testDefaultNamespace, "gpu-"+randSuffix(), plain.Name, 2)} {
			create(&p, nil)
		}
		slice := draSlice("dra-"+randSuffix(), "dra-node", 1, "NVIDIA A100-SXM4-40GB", "gpu-0", "gpu-1")
		create(&slice, nil)
		claim := draClaim("dra-"+randSuffix(), "dra-node", "gpu-1")
		claim.Namespace = testDefaultNamespace
		claim.Spec.Devices.Requests = []resourcev1.DeviceRequest{{Name: "gpu", Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: "gpu.nvidia.com"}}}
		held := claim.Status
		create(&claim, func() { claim.Status = held })

		take := func(r *PlatformInventoryReconciler) []platformv1beta1.InventoryAccelerator {
			GinkgoHelper()
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(inv)})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(inv), inv)).To(Succeed())
			return inv.Status.Accelerators
		}
		on := &PlatformInventoryReconciler{Client: k8sClient, Mapper: k8sClient.RESTMapper(), Reader: k8sClient, AcceleratorInventory: true}
		Expect(take(on)).To(Equal([]platformv1beta1.InventoryAccelerator{
			{Class: "gpu-a100", Mechanism: platformv1beta1.AcceleratorDRA, Sharing: "none", Nodes: 1, Allocatable: 2, Requested: 1},
			{Class: "gpu-l4", Mechanism: platformv1beta1.AcceleratorDevicePlugin, Sharing: "none", Nodes: 2, Allocatable: 5, Requested: 1}}))
		version := inv.ResourceVersion
		_ = take(on)
		Expect(inv.ResourceVersion).To(Equal(version))

		By("the switch turned off: nothing is read for it, and the list is emptied")
		Expect(take(&PlatformInventoryReconciler{Client: k8sClient, Mapper: k8sClient.RESTMapper()})).To(BeEmpty())
	})
})
