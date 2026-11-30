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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	nodev1 "k8s.io/api/node/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/sandboxserver"
)

// native.docker runs a sandbox's container privileged, which only a VM per pod contains: the
// reconciler allows it for root sandboxes under a Kata RuntimeClass and nowhere else.
var _ = Describe("SandboxService native.docker", func() {
	It("allows Docker sandboxes only as root under a Kata RuntimeClass", func() {
		suffix := randSuffix()
		for name, handler := range map[string]string{"dock-kata-" + suffix: "kata-qemu", "dock-runsc-" + suffix: "runsc"} {
			rc := &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Handler: handler}
			Expect(k8sClient.Create(ctx, rc)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, rc) })
		}
		r := &SandboxServiceReconciler{Client: k8sClient}
		svc := func(user, runtime string) *platformv1beta1.SandboxService {
			return &platformv1beta1.SandboxService{Spec: platformv1beta1.SandboxServiceSpec{
				Flavor: platformv1beta1.SandboxServiceFlavorNative, Runtime: runtime,
				Native: &platformv1beta1.SandboxServiceNative{User: user, Docker: true}}}
		}
		refuse := func(ss *platformv1beta1.SandboxService, o sandboxserver.Options) string {
			msg, err := r.refuseDocker(ctx, ss, o)
			Expect(err).NotTo(HaveOccurred())
			return msg
		}
		Expect(refuse(svc(platformv1beta1.SandboxUserRoot, "dock-kata-"+suffix), sandboxserver.Options{})).To(BeEmpty())
		Expect(refuse(svc(platformv1beta1.SandboxUserRoot, "runc"), sandboxserver.Options{})).To(ContainSubstring("shares the host kernel"))
		Expect(refuse(svc(platformv1beta1.SandboxUserRoot, "dock-runsc-"+suffix), sandboxserver.Options{})).To(ContainSubstring("runs handler runsc, not Kata"))
		Expect(refuse(svc(platformv1beta1.SandboxUserRoot, "absent-"+suffix), sandboxserver.Options{})).To(ContainSubstring("not found"))
		Expect(refuse(svc("NonRoot", "dock-kata-"+suffix), sandboxserver.Options{})).To(ContainSubstring("set native.user Root"))
		Expect(refuse(svc(platformv1beta1.SandboxUserRoot, ""), sandboxserver.Options{Substrate: &sandboxserver.SubstrateOptions{}})).
			To(ContainSubstring("agent-sandbox class"))
		By("an agent-sandbox class's RuntimeClass decides, not spec.runtime")
		Expect(refuse(svc(platformv1beta1.SandboxUserRoot, "runc"), sandboxserver.Options{RuntimeClassName: "dock-kata-" + suffix})).To(BeEmpty())
	})
})
