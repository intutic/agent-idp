/*
Copyright 2026.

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
	"encoding/base64"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kubevirtv1alpha1 "github.com/intutic/agent-idp/providers/kubevirt/api/v1alpha1"
)

const (
	testNamespace = "default"
	testToken     = "vm-sandbox-token"
	testDisk      = "quay.io/containerdisks/ubuntu:24.04"
	testExecDisk  = "reg/exec-disk:v1"
	statusField   = "status"
)

var _ = Describe("KubeVirtSandbox Controller", func() {
	It("runs a sandbox as a VirtualMachineInstance and reports it ready at its address", func() {
		ns := testNamespace
		Expect(k8sClient.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: testToken, Namespace: ns},
			StringData: map[string]string{"token": "secret-token"}})).To(Succeed())
		sb := &kubevirtv1alpha1.KubeVirtSandbox{ObjectMeta: metav1.ObjectMeta{Name: "nsbx-a", Namespace: ns},
			Spec: kubevirtv1alpha1.KubeVirtSandboxSpec{Machine: kubevirtv1alpha1.Machine{ContainerDisk: testDisk},
				Sandbox: kubevirtv1alpha1.SandboxRequest{TokenSecretName: testToken, User: "NonRoot",
					PodLabels: map[string]string{"platform.agentidp.io/sandbox-service": "vm"}}}}
		Expect(k8sClient.Create(ctx, sb)).To(Succeed())
		r := &KubeVirtSandboxReconciler{Client: k8sClient, Reader: k8sClient, Scheme: k8sClient.Scheme(), ExecDisk: testExecDisk}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)}
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		ci := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "nsbx-a-cloudinit"}, ci)).To(Succeed())
		Expect(string(ci.Data["userdata"])).To(ContainSubstring("content: " + base64.StdEncoding.EncodeToString([]byte("secret-token"))))
		Expect(ci.Labels).To(HaveKeyWithValue(LabelSandbox, "nsbx-a"), "the cache holds only labelled Secrets")
		vmi := &unstructured.Unstructured{}
		vmi.SetGroupVersionKind(VMIGVK)
		Expect(k8sClient.Get(ctx, req.NamespacedName, vmi)).To(Succeed())
		Expect(vmi.GetLabels()).To(HaveKeyWithValue("platform.agentidp.io/sandbox-service", "vm"))
		// KubeVirt's real schema (test/crds) prunes what it does not know: every part of the VMI the
		// controller writes must survive, the cloud-init Secret first.
		vols, _, _ := unstructured.NestedSlice(vmi.Object, "spec", "volumes")
		Expect(vols).To(HaveLen(3))
		ref, _, _ := unstructured.NestedString(vols[2].(map[string]any), "cloudInitNoCloud", "secretRef", "name")
		Expect(ref).To(Equal("nsbx-a-cloudinit"))
		disks, _, _ := unstructured.NestedSlice(vmi.Object, "spec", "domain", "devices", "disks")
		Expect(disks).To(HaveLen(3))
		cdrom, _, _ := unstructured.NestedString(disks[1].(map[string]any), "cdrom", "bus")
		Expect(cdrom).To(Equal("scsi"))
		ifaces, _, _ := unstructured.NestedSlice(vmi.Object, "spec", "domain", "devices", "interfaces")
		Expect(ifaces).To(HaveLen(1))
		Expect(ifaces[0].(map[string]any)).To(HaveKey("masquerade"))

		By("KubeVirt reporting the VMI running on the pod network, with no Ready condition (no probe)")
		Expect(unstructured.SetNestedField(vmi.Object, map[string]any{"phase": "Running",
			"interfaces": []any{map[string]any{"name": testNamespace, "ipAddress": "10.244.2.7"}}}, statusField)).To(Succeed())
		Expect(k8sClient.Update(ctx, vmi)).To(Succeed()) // the VMI CRD has no status subresource
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, sb)).To(Succeed())
		Expect(sb.Status.Ready).To(BeTrue())
		Expect(sb.Status.Address).To(Equal("10.244.2.7:9000"))
	})

	It("refuses a caller's image through status.failureMessage", func() {
		sb := &kubevirtv1alpha1.KubeVirtSandbox{ObjectMeta: metav1.ObjectMeta{Name: "nsbx-img", Namespace: testNamespace},
			Spec: kubevirtv1alpha1.KubeVirtSandboxSpec{Machine: kubevirtv1alpha1.Machine{ContainerDisk: testDisk},
				Sandbox: kubevirtv1alpha1.SandboxRequest{TokenSecretName: testToken, Image: "python:3.12"}}}
		Expect(k8sClient.Create(ctx, sb)).To(Succeed())
		r := &KubeVirtSandboxReconciler{Client: k8sClient, Reader: k8sClient, Scheme: k8sClient.Scheme(), ExecDisk: testExecDisk}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sb), sb)).To(Succeed())
		Expect(sb.Status.FailureMessage).To(ContainSubstring("not an image"))
		vmi := &unstructured.Unstructured{}
		vmi.SetGroupVersionKind(VMIGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sb), vmi)).NotTo(Succeed())
	})
})
