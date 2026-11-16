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

// Command sandbox-conformance checks a SandboxClass against the Sandbox Provider Contract
// (docs/spec/sandbox-provider-contract.md) in the cluster its kubeconfig names: it runs two Native
// SandboxServices on the class (egress None, and egress Internet), reaches them through kubectl
// port-forward with a service-account token, runs pkg/sandboxconformance, writes the report to
// <out>/<class>.yaml and deletes what it made. It exits 1 when a check fails.
//
//	sandbox-conformance --class gvisor --image python:3.12-slim
//
// A Substrate class needs --namespace to be an onboarded one (its Workspace gives the namespace a
// pool of the class) and an image pinned by digest.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/sandbox"
	"github.com/intutic/agent-idp/pkg/sandboxclass"
	"github.com/intutic/agent-idp/pkg/sandboxconformance"
	"github.com/intutic/agent-idp/pkg/sandboxserver"
)

const (
	mainService     = "conformance"
	internetService = "conformance-internet"
	caller          = "conformance-caller"
)

func main() {
	class := flag.String("class", "", "the SandboxClass to check")
	namespace := flag.String("namespace", "sandbox-conformance", "the namespace to run the services in (created when missing)")
	image := flag.String("image", "docker.io/library/python:3.12-slim", "the sandboxes' image (needs sh and python3; by digest on a Substrate class)")
	callerImage := flag.String("caller-image", "", "runs the images profile: a sandbox from this image, which the services allow")
	out := flag.String("out", "docs/conformance/sandbox", "where the report is written, as <class>.yaml")
	timeout := flag.Duration("timeout", 90*time.Minute, "overall timeout")
	startTimeout := flag.Duration("start-timeout", 5*time.Minute, "how long one sandbox may take to run its first command (longer for VMs by emulation)")
	flag.Parse()
	if *class == "" {
		fmt.Fprintln(os.Stderr, "--class is required")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	report, err := run(ctx, *class, *namespace, *image, *callerImage, *startTimeout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sandbox-conformance:", err)
		os.Exit(1)
	}
	fmt.Print(report.String())
	raw, err := yaml.Marshal(report)
	if err == nil {
		err = os.MkdirAll(*out, 0o755)
	}
	if err == nil {
		err = os.WriteFile(filepath.Join(*out, *class+".yaml"), raw, 0o644)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "writing the report:", err)
		os.Exit(1)
	}
	if !report.Conformant() {
		os.Exit(1)
	}
}

func run(ctx context.Context, className, ns, image, callerImage string, startTimeout time.Duration) (sandboxconformance.Report, error) {
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return sandboxconformance.Report{}, err
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		return sandboxconformance.Report{}, err
	}
	if err := authenticationv1.AddToScheme(scheme); err != nil {
		return sandboxconformance.Report{}, err
	}
	if err := platformv1beta1.AddToScheme(scheme); err != nil {
		return sandboxconformance.Report{}, err
	}
	kube, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return sandboxconformance.Report{}, err
	}
	class := &platformv1beta1.SandboxClass{}
	if err := kube.Get(ctx, client.ObjectKey{Name: className}, class); err != nil {
		return sandboxconformance.Report{}, fmt.Errorf("reading SandboxClass %s: %w", className, err)
	}
	if !meta.IsStatusConditionTrue(class.Status.Conditions, "Ready") {
		return sandboxconformance.Report{}, fmt.Errorf("SandboxClass %s is not Ready here", className)
	}
	report := sandboxconformance.Report{Class: className, Provider: class.Spec.Provider, Isolation: class.Spec.Isolation,
		Date: time.Now().UTC().Format("2006-01-02")}

	var nodes corev1.NodeList
	if err := kube.List(ctx, &nodes); err != nil {
		return report, err
	}
	kernels := make([]string, 0, len(nodes.Items))
	for _, n := range nodes.Items {
		kernels = append(kernels, n.Status.NodeInfo.KernelVersion)
	}

	if err := kube.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil && !apierrors.IsAlreadyExists(err) {
		return report, err
	}
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: caller, Namespace: ns}}
	if err := kube.Create(ctx, sa); err != nil && !apierrors.IsAlreadyExists(err) {
		return report, err
	}
	const max = 6
	images := []string{}
	if callerImage != "" {
		images = append(images, callerImage)
	}
	service := func(name string, egress string, maxSandboxes int32) *platformv1beta1.SandboxService {
		return &platformv1beta1.SandboxService{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: platformv1beta1.SandboxServiceSpec{Flavor: platformv1beta1.SandboxServiceFlavorNative, ClassName: className, Image: image,
				MaxSandboxes: maxSandboxes, IdleTTLSeconds: 600, Callers: []string{ns},
				Native: &platformv1beta1.SandboxServiceNative{Images: images, Egress: egress},
				Auth:   &platformv1beta1.SandboxServiceAuth{ServiceAccounts: []platformv1beta1.SandboxServiceAccount{{Namespace: ns, Name: caller}}}}}
	}
	services := []*platformv1beta1.SandboxService{service(mainService, platformv1beta1.SandboxEgressNone, max),
		service(internetService, platformv1beta1.SandboxEgressInternet, 1)}
	for _, ss := range services {
		if err := kube.Create(ctx, ss); err != nil {
			return report, fmt.Errorf("creating SandboxService %s: %w", ss.Name, err)
		}
	}
	defer func() {
		for _, ss := range services {
			_ = kube.Delete(context.Background(), ss)
		}
	}()

	tr := &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{Audiences: []string{sandboxserver.Audience},
		ExpirationSeconds: ptr.To(int64(7200))}}
	if err := kube.SubResource("token").Create(ctx, sa, tr); err != nil {
		return report, fmt.Errorf("minting the caller's token: %w", err)
	}
	o := sandboxconformance.Options{MaxSandboxes: max, CallerImage: callerImage, StartTimeout: startTimeout,
		Sandboxed: class.Spec.Isolation != platformv1beta1.SandboxIsolationHostKernel, NodeKernels: kernels}
	if o.Address, err = addresses(ctx, kube, class, ns); err != nil {
		return report, err
	}
	for _, ss := range services {
		reason, err := waitServing(ctx, kube, ss)
		if err != nil {
			return report, err
		}
		if reason != "" {
			if ss.Name == mainService {
				return report, fmt.Errorf("SandboxService %s does not serve on class %s: %s", ss.Name, className, reason)
			}
			o.InternetSkipReason = reason
			continue
		}
		base, stop, err := portForward(ctx, ns, sandboxserver.ServerName(ss.Name))
		if err != nil {
			return report, err
		}
		defer stop()
		svc := &sandboxconformance.Service{Base: base, Token: tr.Status.Token}
		if ss.Name == mainService {
			o.Main = svc
		} else {
			o.Internet = svc
		}
	}
	report.Results = sandboxconformance.Run(ctx, o)
	return report, nil
}

// waitServing waits for ss to be Ready; a non-empty reason says why it will not serve (refused).
func waitServing(ctx context.Context, kube client.Client, ss *platformv1beta1.SandboxService) (string, error) {
	deadline := time.Now().Add(10 * time.Minute)
	for {
		live := &platformv1beta1.SandboxService{}
		if err := kube.Get(ctx, client.ObjectKeyFromObject(ss), live); err != nil {
			return "", err
		}
		c := meta.FindStatusCondition(live.Status.Conditions, "Ready")
		switch {
		case c != nil && c.Status == metav1.ConditionTrue:
			return "", nil
		case c != nil && c.Reason == "Invalid":
			return c.Message, nil
		case time.Now().After(deadline):
			msg := "no Ready condition"
			if c != nil {
				msg = c.Reason + ": " + c.Message
			}
			return "", fmt.Errorf("SandboxService %s not Ready after 10 minutes (%s)", ss.Name, msg)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// portForward runs kubectl port-forward to the server's Service and answers its local base URL.
func portForward(ctx context.Context, ns, svc string) (string, func(), error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	cmd := exec.CommandContext(ctx, "kubectl", "-n", ns, "port-forward", "svc/"+svc, fmt.Sprintf("%d:80", port))
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", nil, err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return "", nil, err
	}
	stop := func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }
	ready := make(chan error, 1)
	go func() {
		r := bufio.NewReader(stdout)
		line, err := r.ReadString('\n')
		if err == nil && !strings.Contains(line, "Forwarding from") {
			err = errors.New("kubectl port-forward said: " + line)
		}
		ready <- err
		_, _ = io.Copy(io.Discard, r)
	}()
	select {
	case err := <-ready:
		if err != nil {
			stop()
			return "", nil, err
		}
	case <-time.After(30 * time.Second):
		stop()
		return "", nil, errors.New("kubectl port-forward did not start within 30 seconds")
	}
	return fmt.Sprintf("http://127.0.0.1:%d", port), stop, nil
}

// addresses answers where the cluster reaches a sandbox of the main service, from its object: an
// agent-sandbox Sandbox's pod IP, an external provider's status.address. On a Substrate class it
// answers "" and the check falls back to the address the actor sees itself at.
func addresses(ctx context.Context, kube client.Client, class *platformv1beta1.SandboxClass, ns string) (
	func(context.Context, string) (string, error), error) {
	var gvk schema.GroupVersionKind
	switch class.Spec.Provider {
	case platformv1beta1.SandboxProviderAgentSandbox:
		gvk = sandbox.SandboxGVK
	case platformv1beta1.SandboxProviderExternal:
		kinds, problem, err := sandboxclass.ResolveExternal(ctx, kube, kube.RESTMapper(), class.Spec.External)
		if err != nil {
			return nil, err
		}
		if problem != nil {
			return nil, problem
		}
		gvk = kinds.Sandbox
	default:
		return nil, nil
	}
	return func(ctx context.Context, id string) (string, error) {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(gvk)
		if err := kube.Get(ctx, client.ObjectKey{Namespace: ns, Name: "nsbx-" + id}, obj); err != nil {
			return "", err
		}
		if gvk == sandbox.SandboxGVK {
			ips, _, _ := unstructured.NestedStringSlice(obj.Object, "status", "podIPs")
			if len(ips) == 0 {
				return "", fmt.Errorf("sandbox %s has no pod IP", id)
			}
			return ips[0], nil
		}
		addr, _, _ := unstructured.NestedString(obj.Object, "status", "address")
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return "", fmt.Errorf("sandbox %s's status.address %q: %w", id, addr, err)
		}
		return host, nil
	}, nil
}
