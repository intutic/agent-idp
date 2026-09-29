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
	"fmt"
	"os/exec"
	"strings"
	"sync"

	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// The gateway requires a caller's JWT on every agent's A2A route (P7, agentgateway.inboundAuth):
// every spec calls agents as one workload, a service account in the default namespace (which no
// spec deletes), with a projected token for the gateway's audience — what a real workload mounts.
const (
	gatewayCallerNamespace = "default"
	gatewayCaller          = "e2e-gateway-caller"
	gatewayAudience        = "agentidp-gateway"
)

var (
	gatewayTokenOnce sync.Once
	gatewayTokenMemo string
)

// gatewayToken is the e2e caller's token for the gateway, minted once per run.
func gatewayToken() string {
	gatewayTokenOnce.Do(func() { gatewayTokenMemo = callerToken(gatewayCallerNamespace, gatewayCaller) })
	ExpectWithOffset(1, gatewayTokenMemo).NotTo(BeEmpty(), "no gateway token was minted for the e2e caller")
	return gatewayTokenMemo
}

// callerToken ensures service account name in namespace and mints a token for the gateway's
// audience (6h: longer than any run).
func callerToken(namespace, name string) string {
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(fmt.Sprintf("apiVersion: v1\nkind: ServiceAccount\nmetadata: {name: %s, namespace: %s}\n", name, namespace))
	_, err := utils.Run(cmd)
	ExpectWithOffset(2, err).NotTo(HaveOccurred())
	token, err := utils.Run(exec.Command("kubectl", "-n", namespace, "create", "token", name, "--audience", gatewayAudience, "--duration", "6h"))
	ExpectWithOffset(2, err).NotTo(HaveOccurred())
	return strings.TrimSpace(token)
}

// gatewayAuthHeader is the header every call to an agent carries.
func gatewayAuthHeader() string { return "Authorization: Bearer " + gatewayToken() }

// gatewayAuthShell is gatewayAuthHeader as a quoted curl argument for a shell script.
func gatewayAuthShell() string { return "-H '" + gatewayAuthHeader() + "'" }
