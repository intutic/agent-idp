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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// ensureHarnessClass creates a HarnessClass named name, as the chart does for the built-in
// types, so agents of that type are admitted; an existing one is left alone.
func ensureHarnessClass(name string, caps platformv1beta1.HarnessClassCapabilities) {
	hc := &platformv1beta1.HarnessClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: platformv1beta1.HarnessClassSpec{
			Image:        platformv1beta1.HarnessClassImage{Repository: "ghcr.io/intutic/harness-" + name, Tag: "dev"},
			Capabilities: caps,
		},
	}
	if err := k8sClient.Create(ctx, hc); err != nil {
		Expect(err.Error()).To(ContainSubstring("already exists"))
	}
}

// The HarnessClass schema carries every rule a class is held to (CEL), so it is enforced even
// while the operator is not serving admission, as when the chart installs the built-in classes.
var _ = Describe("HarnessClass schema", func() {
	class := func(name string) *platformv1beta1.HarnessClass {
		return &platformv1beta1.HarnessClass{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       platformv1beta1.HarnessClassSpec{Image: platformv1beta1.HarnessClassImage{Repository: "ghcr.io/example/harness", Tag: "1"}},
		}
	}
	refused := func(hc *platformv1beta1.HarnessClass, want string) {
		GinkgoHelper()
		err := k8sClient.Create(ctx, hc)
		Expect(err).To(HaveOccurred(), "%s should be refused", hc.Name)
		Expect(err.Error()).To(ContainSubstring(want))
	}

	It("admits a class with a tag or a digest, and refuses neither or both (CEL)", func() {
		hc := class(uniqueName("tagged"))
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, hc) })

		pinned := class(uniqueName("pinned"))
		pinned.Spec.Image = platformv1beta1.HarnessClassImage{Repository: "ghcr.io/example/harness",
			Digest: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
		Expect(k8sClient.Create(ctx, pinned)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pinned) })

		both := class(uniqueName("both"))
		both.Spec.Image.Digest = pinned.Spec.Image.Digest
		refused(both, "set exactly one of image.tag and image.digest")
		neither := class(uniqueName("neither"))
		neither.Spec.Image.Tag = ""
		refused(neither, "set exactly one of image.tag and image.digest")
	})

	It("refuses the built-in type names and names a harness.type could not spell (CEL)", func() {
		for _, name := range []string{"declarative", "custom", "external"} {
			refused(class(name), "are built-in harness types")
		}
		refused(class("my.harness"), "a HarnessClass name is lowercase letters and digits")
	})

	It("refuses default env the platform sets itself, and a valueFrom naming no Secret or ConfigMap key (CEL)", func() {
		hc := class(uniqueName("reserved"))
		hc.Spec.Defaults.Env = []platformv1beta1.HarnessEnvVar{{Name: "TOOL_SEARCH_URL", Value: "x"}}
		refused(hc, "defaults.env may not set a name the platform sets itself")

		// Intutic's gates read INTUTIC_* (INTUTIC_GUARD_DISABLE, INTUTIC_SNAPSHOT_RULES): a class
		// may not turn them off.
		hc = class(uniqueName("intutic"))
		hc.Spec.Defaults.Env = []platformv1beta1.HarnessEnvVar{{Name: "INTUTIC_GUARD_DISABLE", Value: "1"}}
		refused(hc, "defaults.env may not set a name the platform sets itself")

		hc = class(uniqueName("fieldref"))
		hc.Spec.Defaults.Env = []platformv1beta1.HarnessEnvVar{{Name: "NODE", ValueFrom: &platformv1beta1.HarnessEnvVarSource{}}}
		refused(hc, "valueFrom names exactly one of secretKeyRef and configMapKeyRef")
	})

	It("refuses kagentBYO without the harness's command, which kagent runs after the bridge (CEL)", func() {
		hc := class(uniqueName("byo-nocmd"))
		hc.Spec.Capabilities.KagentBYO = true
		refused(hc, "capabilities.kagentBYO needs defaults.command")

		hc = class(uniqueName("byo"))
		hc.Spec.Capabilities.KagentBYO = true
		hc.Spec.Defaults.Command = []string{"python3", "/app/main.py"}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, hc) })
	})

	It("needs a bridge to serve the contract on a port of its own, outside kagent byo (CEL)", func() {
		bridge := &platformv1beta1.HarnessClassBridge{Image: platformv1beta1.HarnessClassImage{Repository: "ghcr.io/example/bridge", Tag: "1"}}
		hc := class(uniqueName("bridge-noport"))
		hc.Spec.Bridge = bridge
		refused(hc, "set a2aPort, and not to 8080")

		hc = class(uniqueName("bridge-8080"))
		hc.Spec.Bridge, hc.Spec.A2APort = bridge, 8080
		refused(hc, "set a2aPort, and not to 8080")

		hc = class(uniqueName("bridge-byo"))
		hc.Spec.Bridge, hc.Spec.A2APort = bridge, 8081
		hc.Spec.Capabilities.KagentBYO = true
		hc.Spec.Defaults.Command = []string{"/bridge"}
		refused(hc, "runs in agent-sandbox, not as a kagent byo Harness")

		hc = class(uniqueName("bridged"))
		hc.Spec.Bridge, hc.Spec.A2APort = bridge, 8081
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, hc) })
	})

})
