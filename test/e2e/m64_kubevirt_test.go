//go:build e2e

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

package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M64: the KubeVirt sandbox provider (providers/kubevirt), the first provider outside the core, on
// its external SandboxClass: the Sandbox Provider Contract's conformance suite passes through a
// Native SandboxService whose sandboxes are KubeVirt VMs. Skipped where the provider is not
// installed (bootstrap WITH_KUBEVIRT=1). On x86_64 nodes without /dev/kvm KubeVirt emulates the guest
// and each boot takes minutes, so there it runs only with E2E_KUBEVIRT_EMULATION=1 (about an hour).
// On arm64 without /dev/kvm no guest boots (install-kubevirt.sh refuses): it runs on the GCE KVM lane
// (hack/lanes/gce-kvm.sh kubevirt, then e2e 'M64:').
var _ = Describe("M64: [long] KubeVirt sandboxes through the Sandbox Provider Contract", Ordered, func() {
	const class = "kubevirt-ubuntu"

	It("passes the conformance suite", func() {
		if _, err := utils.Run(exec.Command("kubectl", "get", "sandboxclass", class)); err != nil {
			Skip("the KubeVirt sandbox provider is not installed (bootstrap WITH_KUBEVIRT=1): " + err.Error())
		}
		emulated, err := utils.Run(exec.Command("kubectl", "-n", "kubevirt", "get", "kubevirt", "kubevirt",
			"-o", "jsonpath={.spec.configuration.developerConfiguration.useEmulation}"))
		Expect(err).NotTo(HaveOccurred())
		startTimeout := "5m"
		if strings.TrimSpace(emulated) == "true" {
			if os.Getenv("E2E_KUBEVIRT_EMULATION") == "" {
				Skip("KubeVirt emulates guests here (no /dev/kvm): set E2E_KUBEVIRT_EMULATION=1 to run it, about an hour")
			}
			startTimeout = "20m"
		}
		root, err := utils.GetProjectDir()
		Expect(err).NotTo(HaveOccurred())
		out := filepath.Join(root, "docs", "conformance", "sandbox")
		cmd := exec.Command("go", "run", "./cmd/sandbox-conformance", "--class", class, "--namespace", "e2e-m64",
			"--start-timeout", startTimeout, "--timeout", "150m", "--out", out)
		cmd.Dir = root
		report, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), report)
		Expect(report).NotTo(ContainSubstring("FAIL "))
		Expect(filepath.Join(out, class+".yaml")).To(BeAnExistingFile())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", "e2e-m64", "--ignore-not-found", "--wait=false"))
	})
})
