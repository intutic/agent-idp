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

package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"k8s.io/client-go/kubernetes"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/client/config"

	"github.com/intutic/agent-idp/pkg/harness/conformance"
)

var (
	posture    = flag.String("posture", "", "<namespace>/<pod> of a running sandbox: check ARC-19 and ARC-20 in the cluster instead of --url")
	refuse     = flag.String("refuse", "", "with --posture, comma-separated host:port addresses the sandbox must not reach (another tenant's pod)")
	probeImage = flag.String("probe-image", conformance.DefaultProbeImage, "with --posture, the egress probe's image (a shell, curl and nslookup)")
)

func init() {
	runPosture = func(timeout time.Duration) (int, bool) {
		if *posture == "" {
			return 0, false
		}
		return checkPosture(*posture, *refuse, *probeImage, timeout), true
	}
}

// checkPosture runs the in-cluster checks and answers the exit code.
func checkPosture(target, refuse, probeImage string, timeout time.Duration) int {
	ns, pod, ok := strings.Cut(target, "/")
	if !ok || ns == "" || pod == "" {
		fmt.Fprintln(os.Stderr, "--posture is <namespace>/<pod>")
		return 2
	}
	cfg, err := ctrlconfig.GetConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent-conformance: loading the kubeconfig: %v\n", err)
		return 2
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent-conformance: %v\n", err)
		return 2
	}
	opts := conformance.PostureOptions{Client: cs, Namespace: ns, Pod: pod, ProbeImage: probeImage}
	if refuse != "" {
		opts.Refuse = strings.Split(refuse, ",")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	rep := conformance.Posture(ctx, opts)
	fmt.Print(rep.String())
	if !rep.Conformant() {
		return 1
	}
	return 0
}
