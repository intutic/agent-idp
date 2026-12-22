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
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	// +kubebuilder:scaffold:imports
)

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

// Fixture constants shared across this package's webhook test files.
// sandboxRuntimeRunc (production code) is reused directly rather than re-declared.
const (
	testNamespace         = "default"
	testProviderAnthropic = "anthropic"
	testProviderOpenAI    = "openai"
	testHarnessTypeCustom = "Custom"
	testHarnessImage      = "ghcr.io/agentidp/harness-echo:dev"
)

var (
	ctx       context.Context
	cancel    context.CancelFunc
	k8sClient client.Client
	cfg       *rest.Config
	testEnv   *envtest.Environment
)

func TestAPIs(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecs(t, "Webhook Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	ctx, cancel = context.WithCancel(context.TODO())

	var err error
	err = platformv1beta1.AddToScheme(scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	// +kubebuilder:scaffold:scheme

	By("bootstrapping test environment")
	testEnv = &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "..", "config", "crd", "bases"),
			// The upstream CRDs admission rules read: OCM's ClusterClaim (the cluster-isolation
			// rule's "this cluster is the tenant's reserved spoke" branch), and agent-sandbox's
			// warm pool and template (a shared pool must run the image the agent names).
			// Everything else in test/crds/external is controller-side.
			filepath.Join("..", "..", "..", "test", "crds", "external", "ocm-clusterclaims.yaml"),
			filepath.Join("..", "..", "..", "test", "crds", "external", "agent-sandbox-sandboxtemplates.yaml"),
			filepath.Join("..", "..", "..", "test", "crds", "external", "agent-sandbox-sandboxwarmpools.yaml"),
		},
		ErrorIfCRDPathMissing: false,

		WebhookInstallOptions: envtest.WebhookInstallOptions{
			Paths: []string{filepath.Join("..", "..", "..", "config", "webhook")},
		},
	}

	// Retrieve the first found binary directory to allow running tests from IDEs
	if getFirstFoundEnvTestBinaryDir() != "" {
		testEnv.BinaryAssetsDirectory = getFirstFoundEnvTestBinaryDir()
	}

	// cfg is defined in this file globally.
	cfg, err = testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())

	// start webhook server using Manager.
	webhookInstallOptions := &testEnv.WebhookInstallOptions
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme.Scheme,
		WebhookServer: webhook.NewServer(webhook.Options{
			Host:    webhookInstallOptions.LocalServingHost,
			Port:    webhookInstallOptions.LocalServingPort,
			CertDir: webhookInstallOptions.LocalServingCertDir,
		}),
		LeaderElection: false,
		Metrics:        metricsserver.Options{BindAddress: "0"},
	})
	Expect(err).NotTo(HaveOccurred())

	// The ManagedAgent validator counts a tenant's agents through the spec.tenantRef index that
	// cmd/main.go registers via controller.SetupIndexers; this suite cannot import that package.
	Expect(mgr.GetFieldIndexer().IndexField(ctx, &platformv1beta1.ManagedAgent{}, "spec.tenantRef",
		func(obj client.Object) []string {
			ma := obj.(*platformv1beta1.ManagedAgent)
			if ma.Spec.TenantRef == "" {
				return nil
			}
			return []string{ma.Spec.TenantRef}
		})).To(Succeed())

	err = SetupManagedAgentWebhookWithManager(mgr)
	Expect(err).NotTo(HaveOccurred())

	err = SetupModelRouteWebhookWithManager(mgr)
	Expect(err).NotTo(HaveOccurred())

	err = SetupModelPoolWebhookWithManager(mgr)
	Expect(err).NotTo(HaveOccurred())

	err = SetupTelemetryPolicyWebhookWithManager(mgr)
	Expect(err).NotTo(HaveOccurred())

	err = SetupApprovalRequestStatusWebhookWithManager(mgr, envtestAdminUsername) // the delegate: see the delegated-decision spec
	Expect(err).NotTo(HaveOccurred())

	err = SetupAgentWorkflowWebhookWithManager(mgr)
	Expect(err).NotTo(HaveOccurred())

	err = SetupRuntimeConnectorWebhookWithManager(mgr)
	Expect(err).NotTo(HaveOccurred())

	err = SetupMemoryBindingWebhookWithManager(mgr)
	Expect(err).NotTo(HaveOccurred())

	err = SetupFleetClusterWebhookWithManager(mgr)
	Expect(err).NotTo(HaveOccurred())

	SetupDecodableWebhookWithManager(mgr)

	// +kubebuilder:scaffold:webhook

	go func() {
		defer GinkgoRecover()
		err = mgr.Start(ctx)
		Expect(err).NotTo(HaveOccurred())
	}()

	// wait for the webhook server to get ready.
	dialer := &net.Dialer{Timeout: time.Second}
	addrPort := fmt.Sprintf("%s:%d", webhookInstallOptions.LocalServingHost, webhookInstallOptions.LocalServingPort)
	Eventually(func() error {
		conn, err := tls.DialWithDialer(dialer, "tcp", addrPort, &tls.Config{InsecureSkipVerify: true})
		if err != nil {
			return err
		}

		return conn.Close()
	}).Should(Succeed())
})

var _ = AfterSuite(func() {
	By("tearing down the test environment")
	cancel()
	Eventually(func() error {
		return testEnv.Stop()
	}, time.Minute, time.Second).Should(Succeed())
})

// getFirstFoundEnvTestBinaryDir locates the first binary in the specified path.
// ENVTEST-based tests depend on specific binaries, usually located in paths set by
// controller-runtime. When running tests directly (e.g., via an IDE) without using
// Makefile targets, the 'BinaryAssetsDirectory' must be explicitly configured.
//
// This function streamlines the process by finding the required binaries, similar to
// setting the 'KUBEBUILDER_ASSETS' environment variable. To ensure the binaries are
// properly set up, run 'make setup-envtest' beforehand.
func getFirstFoundEnvTestBinaryDir() string {
	basePath := filepath.Join("..", "..", "..", "bin", "k8s")
	entries, err := os.ReadDir(basePath)
	if err != nil {
		logf.Log.Error(err, "Failed to read directory", "path", basePath)
		return ""
	}
	for _, entry := range entries {
		if entry.IsDir() {
			return filepath.Join(basePath, entry.Name())
		}
	}
	return ""
}

// deleteAndWait deletes obj and blocks until the API server reports it gone.
//
// k8sClient.Delete returns as soon as the delete is ACCEPTED, not when the object is
// actually removed, so `DeferCleanup(func() { deleteAndWait(obj) })` lets the
// next spec start while the object is still there. That is harmless for most tests and not
// harmless here: several of these webhooks decide by looking at what ALREADY EXISTS — at
// most one default TelemetryPolicy per namespace, a toolBindingRef that must resolve — so a
// leftover makes the next spec fail on a rule that is working correctly.
//
// Caught in CI rather than locally (run 35721087111, 3 of 41 specs: "namespace \"default\"
// already has a default TelemetryPolicy", and a toolBindingRef that no longer resolved).
// The window is invisible on a fast machine with a local envtest and opens up on a loaded
// 2-core runner, which is exactly the kind of flake that gets re-run until it passes and
// never fixed.
func deleteAndWait(obj client.Object) {
	GinkgoHelper()
	Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
	if _, isNamespace := obj.(*corev1.Namespace); isNamespace {
		// envtest runs no namespace controller, so a deleted Namespace stays Terminating
		// forever and waiting on it would hang every spec that makes one. Namespaces are
		// also the one object here whose lingering does not confuse a later spec: each is
		// uniquely named, and the webhooks under test key off objects INSIDE a namespace,
		// never off the namespace itself.
		return
	}
	key := client.ObjectKeyFromObject(obj)
	Eventually(func() bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, key, obj))
	}, 15*time.Second, 50*time.Millisecond).Should(BeTrue(),
		"%T %s was still present after Delete; a later spec would see it", obj, key)
}
