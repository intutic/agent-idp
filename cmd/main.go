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
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/internal/apiserver"
	"github.com/intutic/agent-idp/internal/apiserver/console"
	"github.com/intutic/agent-idp/internal/controller"
	webhookv1beta1 "github.com/intutic/agent-idp/internal/webhook/v1beta1"
	"github.com/intutic/agent-idp/pkg/costsource"
	"github.com/intutic/agent-idp/pkg/guardrails"
	"github.com/intutic/agent-idp/pkg/guardrails/intuticshim"
	"github.com/intutic/agent-idp/pkg/guardrails/nemoshim"
	"github.com/intutic/agent-idp/pkg/guardrails/presidio"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/kagent/instance"
	"github.com/intutic/agent-idp/pkg/kai"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/memory"
	"github.com/intutic/agent-idp/pkg/memory/kaitorag"
	"github.com/intutic/agent-idp/pkg/memory/milvus"
	"github.com/intutic/agent-idp/pkg/memory/pgvector"
	"github.com/intutic/agent-idp/pkg/metering"
	"github.com/intutic/agent-idp/pkg/netpolicy"
	argopipeline "github.com/intutic/agent-idp/pkg/pipelinerunner/argo"
	"github.com/intutic/agent-idp/pkg/promq"
	"github.com/intutic/agent-idp/pkg/substrate"
	"github.com/intutic/agent-idp/pkg/substrate/ateapipb"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(platformv1beta1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
func main() {
	var metricsAddr string
	var apiAddr, apiCertPath, apiDexURL string
	var substrateRelayAddr string
	var substrateRelayPort int
	var substrateRelayOnly bool
	var apiOIDC apiserver.OIDCConfig
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var tlsOpts []func(*tls.Config)
	var kubeAPIQPS float64
	var kubeAPIBurst int
	var managedAgentMaxConcurrentReconciles int
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&apiAddr, "api-bind-address", ":8091", "The address the platform API + console (row 5) binds to; \"0\" disables it.")
	flag.StringVar(&substrateRelayAddr, "substrate-relay-bind-address", "0",
		"The address the relay from sandbox servers to Agent Substrate's router binds to in this process; \"0\" serves none here.")
	flag.IntVar(&substrateRelayPort, "substrate-relay-port", 0,
		"The port of Service agentidp-substrate-relay, where sandbox servers reach the relay when it runs in its own Deployment; 0 when none does.")
	flag.BoolVar(&substrateRelayOnly, "substrate-relay-only", false,
		"Serve only the relay to Agent Substrate's router (at --substrate-relay-bind-address): no controllers, webhooks or APIs.")
	flag.StringVar(&apiCertPath, "api-cert-path", "", "The directory that contains the platform API's tls.crt/tls.key; empty generates a self-signed pair.")
	flag.StringVar(&apiOIDC.IssuerURL, "api-oidc-issuer-url", "",
		"An OpenID Connect issuer whose ID tokens the platform API accepts besides Kubernetes tokens; empty disables OIDC sign-in.")
	flag.StringVar(&apiOIDC.ClientID, "api-oidc-client-id", "agentidp-console", "The audience OIDC ID tokens must carry.")
	flag.StringVar(&apiOIDC.JWKSURL, "api-oidc-jwks-url", "",
		"Where to fetch the issuer's signing keys (its in-cluster address); empty discovers them from the issuer.")
	flag.StringVar(&apiOIDC.UsernameClaim, "api-oidc-username-claim", "email", "The ID token claim that names the impersonated user.")
	flag.StringVar(&apiOIDC.GroupsClaim, "api-oidc-groups-claim", "groups", "The ID token claim that lists the impersonated groups.")
	flag.StringVar(&apiOIDC.UsernamePrefix, "api-oidc-username-prefix", "oidc:", "Prefixed to OIDC user names, so none can be taken for a Kubernetes user.")
	flag.StringVar(&apiOIDC.GroupsPrefix, "api-oidc-groups-prefix", "oidc:", "Prefixed to OIDC group names.")
	flag.StringVar(&apiDexURL, "api-dex-url", "", "The bundled Dex's in-cluster URL, served under /dex/ on the API's origin; empty serves none.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	// kube-api-qps/kube-api-burst: client-go's own defaults (QPS 5, Burst 10) throttle
	// this operator's own API client long before the API server or this operator's own
	// reconcile logic becomes the bottleneck — found live while prepping M12's
	// multi-hundred-ManagedAgent load test (every reconcile facet issues several SSA
	// Apply/Get calls; at any real concurrent-agent scale the default budget is consumed
	// almost immediately). Defaults raised well above client-go's own, not left at them.
	flag.Float64Var(&kubeAPIQPS, "kube-api-qps", 50, "QPS to use for the Kubernetes API client (client-go default is 5).")
	flag.IntVar(&kubeAPIBurst, "kube-api-burst", 100, "Burst to use for the Kubernetes API client (client-go default is 10).")
	flag.IntVar(&managedAgentMaxConcurrentReconciles, "managedagent-max-concurrent-reconciles", 4,
		"Concurrent ManagedAgent reconciles — the other hard throughput ceiling alongside kube-api-qps/kube-api-burst.")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("Disabling HTTP/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.24.1/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.24.1/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	restConfig := ctrl.GetConfigOrDie()
	restConfig.QPS = float32(kubeAPIQPS)
	restConfig.Burst = kubeAPIBurst

	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "agent-idp.platform.agentidp.io",
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	// OpenShift's restricted SecurityContextConstraints assign pods' user and fsGroup from the
	// namespace's range and refuse fixed ones: the pods the operator renders then leave them unset.
	disco := discovery.NewDiscoveryClientForConfigOrDie(restConfig)
	_, sccErr := disco.ServerResourcesForGroupVersion("security.openshift.io/v1")
	assignedIDs := sccErr == nil
	if assignedIDs {
		setupLog.Info("OpenShift detected: rendered pods take their user and fsGroup from the namespace")
	}

	if substrateRelayOnly {
		runSubstrateRelay(mgr, substrateRelayAddr)
		return
	}

	if err := controller.SetupIndexers(context.Background(), mgr.GetFieldIndexer()); err != nil {
		setupLog.Error(err, "Failed to set up field indexers")
		os.Exit(1)
	}

	if err := mgr.Add(&controller.SandboxGCSweeper{Client: mgr.GetClient()}); err != nil {
		setupLog.Error(err, "Failed to register the sandbox GC sweeper")
		os.Exit(1)
	}
	if err := mgr.Add(&controller.ApprovalsAPIServer{Client: mgr.GetClient()}); err != nil {
		setupLog.Error(err, "Failed to register the approvals API server")
		os.Exit(1)
	}
	// Row 5 (M28): the platform API + console. Authenticates with TokenReviews and impersonates
	// the caller for every Kubernetes call; the metering store is attached below once opened.
	var platformAPI *apiserver.Server
	if apiAddr != "0" {
		platformAPI = &apiserver.Server{
			Config: mgr.GetConfig(), Scheme: mgr.GetScheme(), Mapper: mgr.GetRESTMapper(),
			Addr: apiAddr, CertDir: apiCertPath, Console: console.FS(), DexURL: apiDexURL,
		}
		// The conversations API: uncached, so a session it just opened reads back at once.
		if gw, gwNS := os.Getenv("AGENTGATEWAY_NAME"), os.Getenv("AGENTGATEWAY_NAMESPACE"); gw != "" && gwNS != "" {
			direct, err := client.New(mgr.GetConfig(), client.Options{Scheme: mgr.GetScheme(), Mapper: mgr.GetRESTMapper()})
			if err != nil {
				setupLog.Error(err, "Failed to build the platform API's client")
				os.Exit(1)
			}
			platformAPI.Client, platformAPI.Sessions = direct, &controller.GatewayExtProcSessionBroker{Client: direct}
			platformAPI.GatewayURL = fmt.Sprintf("http://%s.%s.svc.cluster.local", gw, gwNS)
			platformAPI.GatewayAudience = os.Getenv("GATEWAY_AUTH_AUDIENCE")
		}
		if apiOIDC.IssuerURL != "" {
			platformAPI.OIDC = &apiOIDC
		}
		if err := mgr.Add(platformAPI); err != nil {
			setupLog.Error(err, "Failed to register the platform API server")
			os.Exit(1)
		}
	}

	// Register the first-party guardian shim as the "intutic" GuardrailProvider. Must run
	// from here, not a package init() (see guardrails.Register's doc) — this is what lets
	// the M3 admission webhook's checkGuardrailAvailability recognize the provider instead
	// of warning "not installed on this cluster" for every guardrail-enabled ManagedAgent.
	guardrails.Register(intuticshim.ProviderName, func() guardrails.Provider {
		return &intuticshim.Intutic{Image: os.Getenv("GUARDIAN_IMAGE")}
	})

	// intutic-proxy is the guardian with Intutic's own proxy beside it, and its tool-call gates in
	// the sandbox, registered when the chart names their images (guardrails.intuticProxy).
	if image := os.Getenv("INTUTIC_PROXY_IMAGE"); image != "" {
		gates := os.Getenv("INTUTIC_GATES_IMAGE")
		guardrails.Register(intuticshim.IntuticProxyProviderName, func() guardrails.Provider {
			return &intuticshim.IntuticProxy{Intutic: intuticshim.Intutic{Image: os.Getenv("GUARDIAN_IMAGE")}, ProxyImage: image, GatesImage: gates}
		})
	}

	// presidio/nemo are registered only when their backing service URLs are actually
	// configured — deliberately NOT unconditional like intutic above. Registering a
	// provider guardian has nothing to delegate to would make GuardrailReady/the M3
	// webhook's availability check claim a capability that silently no-ops at request
	// time; leaving it unregistered when unconfigured keeps ProviderNotRegistered (see
	// internal/controller/guardrail.go) a meaningful, reachable signal instead of dead
	// code, matching the values-gated chart deployments in
	// charts/agent-idp/templates/guardrails/{presidio,nemo}.yaml.
	if analyzerURL, anonymizerURL := os.Getenv("PRESIDIO_ANALYZER_URL"), os.Getenv("PRESIDIO_ANONYMIZER_URL"); analyzerURL != "" && anonymizerURL != "" {
		guardrails.Register(presidio.ProviderName, func() guardrails.Provider {
			return &presidio.Presidio{AnalyzerURL: analyzerURL, AnonymizerURL: anonymizerURL}
		})
	}
	// NEMO_SHIM_ENABLED is a plain boolean gate, not a URL: unlike presidio.Presidio (whose
	// Evaluate() makes a real HTTP call and so needs a default target URL), nemoshim's
	// Evaluate() runs its heuristic locally in-process (see that type's doc) — the actual
	// per-request URL guardian's proxy delegates to at request time always comes from the
	// resolved GuardrailPolicy's own providerConfig["nemo.shimUrl"], never from operator
	// env config, so there is no URL value for this Go type to hold.
	if os.Getenv("NEMO_SHIM_ENABLED") == "true" {
		guardrails.Register(nemoshim.ProviderName, func() guardrails.Provider {
			return &nemoshim.NemoShim{}
		})
	}

	// M20: the memory providers, registered unconditionally (each only talks to the
	// Kubernetes API and whatever endpoint a MemoryClass itself names, no operator-level
	// config gate): pgvector (a schema + role per binding), milvus (a collection + user per
	// binding, M20b) and kaito-rag (a RAGEngine per binding in the binding's namespace, M20c;
	// its NetworkPolicy admits memory-mcp's namespace).
	memory.Register(platformv1beta1.MemoryProviderPgvector, func() memory.Provisioner {
		return &pgvector.Provisioner{Client: mgr.GetClient()}
	})
	memory.Register(platformv1beta1.MemoryProviderMilvus, func() memory.Provisioner {
		return &milvus.Provisioner{Client: mgr.GetClient()}
	})
	memory.Register(platformv1beta1.MemoryProviderKaitoRAG, func() memory.Provisioner {
		return &kaitorag.Provisioner{Client: mgr.GetClient(), MemoryMCPNamespace: envOr("MEMORY_MCP_NAMESPACE", "agentidp-system")}
	})

	// LITELLM_BASE_URL/LITELLM_MASTER_KEY are unset unless the M7 provider router is
	// deployed (hack/kind/bootstrap.sh sets both in dev/e2e). Nil client = every
	// ExternalAPI ManagedAgent's model path falls back to TEST_MODEL_BASE_URL_OVERRIDE or
	// a direct provider call — see KagentModelReconciler's doc.
	var liteLLMClient *litellm.Client
	var liteLLMBaseURL string
	if base := os.Getenv("LITELLM_BASE_URL"); base != "" {
		liteLLMClient = litellm.NewClient(base, os.Getenv("LITELLM_MASTER_KEY"), nil)
		liteLLMBaseURL = base + "/v1"
	}

	// USAGE_POSTGRES_DSN is unset unless the M9 metering pipeline is deployed
	// (hack/kind/bootstrap.sh sets it in dev/e2e via the usage-postgres-dsn Secret). Nil
	// store = AgentSessionReconciler degrades to a requeue-only no-op and
	// MeteringActivityProvider's read side simply finds nothing — same "start degraded, not
	// crashed" posture as the liteLLMClient nil-ability above, not a fatal setup error.
	var usageStore *metering.Store
	if dsn := os.Getenv("USAGE_POSTGRES_DSN"); dsn != "" {
		// usage-postgres starts beside the operator on a fresh install, and a store that fails
		// here stays nil until the next restart: retry for a while, well inside the liveness
		// probe's first ~55 s (found on single-node OKD, 2026-11-29: sandbox_seconds never billed).
		deadline := time.Now().Add(40 * time.Second)
		for {
			openCtx, cancel := context.WithDeadline(context.Background(), deadline)
			usageStore, err = metering.Open(openCtx, dsn)
			cancel()
			if err == nil || time.Until(deadline) < 5*time.Second {
				break
			}
			time.Sleep(3 * time.Second)
		}
		if err != nil {
			setupLog.Error(err, "Failed to connect to usage-postgres; session-metering will stay a no-op until this is fixed")
		}
	}

	// KAGENT_API_VERSION may only name kagent 1.0's v1alpha3 (or be unset); anything else, kagent
	// 0.10's v1alpha2 included, is fatal: rendering against an API this operator no longer speaks
	// is worse than not starting.
	kagentAPI, err := kagent.ParseAPIVersion(os.Getenv("KAGENT_API_VERSION"))
	if err != nil {
		setupLog.Error(err, "invalid KAGENT_API_VERSION")
		os.Exit(1)
	}
	substrateAPI, substrateRelay := setupSubstrate(mgr, substrateRelayAddr, substrateRelayPort)
	kagentOptions := controller.KagentOptions{
		API:              kagentAPI,
		Namespace:        os.Getenv("KAGENT_NAMESPACE"),
		WorkerPool:       os.Getenv("KAGENT_WORKER_POOL"),
		SnapshotLocation: os.Getenv("KAGENT_SNAPSHOT_LOCATION"),
		ADKImage:         os.Getenv("KAGENT_ADK_IMAGE"),
		GRPCEndpoint:     os.Getenv("KAGENT_GRPC_ENDPOINT"),
		Principal:        os.Getenv("KAGENT_PRINCIPAL"),
	}
	// The Session broker dials lazily, so an operator without a reachable kagent controller (a
	// cluster without kagent) still starts.
	var instanceBroker instance.Broker = &instance.GRPCBroker{Endpoint: kagentOptions.GRPCTarget(), Principal: kagentOptions.Principal}
	setupLog.Info("kagent adapter", "apiVersion", kagentAPI.Version, "namespace", kagentOptions.Namespace)

	// D17 collector-level sampling: set by the chart whenever metering is enabled. Unset
	// leaves the collector's configuration to whoever else owns it.
	var collectorOptions *controller.CollectorOptions
	if name := os.Getenv("OTEL_COLLECTOR_CONFIGMAP"); name != "" {
		collectorOptions = &controller.CollectorOptions{
			ConfigMapName:       name,
			DeploymentName:      envOr("OTEL_COLLECTOR_DEPLOYMENT", "otel-collector"),
			UsageIngestEndpoint: envOr("USAGE_INGEST_OTLP_ENDPOINT", "http://usage-ingest:4318"),
			QueueDir:            envOr("OTEL_COLLECTOR_QUEUE_DIR", "/var/lib/otelcol/queue"),
		}
	}

	// Slice G: guardians post their decisions to usage-ingest whenever metering is on.
	decisionLogURL := ""
	if collectorOptions != nil {
		decisionLogURL = strings.TrimRight(collectorOptions.UsageIngestEndpoint, "/") + "/v1/decisions"
	}

	// TEST_MODEL_BASE_URL_OVERRIDE is unset in production; kind/CI e2e sets it to point
	// every ExternalAPI ManagedAgent's ModelConfig/harness env at mockllm without real
	// provider keys. See ManagedAgentReconciler.TestModelBaseURLOverride's doc.
	// GATEWAY_EXTPROC_POD_LABELS ("k=v,...") names the ext-proc pods a sandboxed harness admits
	// ingress from; the chart sets it next to SESSION_ROUTER_ADDR.
	extProcPodLabels, err := labels.ConvertSelectorToLabelsMap(os.Getenv("GATEWAY_EXTPROC_POD_LABELS"))
	if err != nil {
		setupLog.Error(err, "Invalid GATEWAY_EXTPROC_POD_LABELS")
		os.Exit(1)
	}
	// P7: the issuers callers' tokens are accepted from on every agent's A2A route.
	inboundAuth, err := controller.InboundAuthProviders(os.Getenv, func() (string, error) {
		clientset, err := kubernetes.NewForConfig(mgr.GetConfig())
		if err != nil {
			return "", err
		}
		discoverCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return controller.ServiceAccountIssuer(discoverCtx, clientset.Discovery().RESTClient())
	})
	if err != nil {
		setupLog.Error(err, "Invalid gateway inbound authentication settings")
		os.Exit(1)
	}
	for _, p := range inboundAuth {
		setupLog.Info("Gateway inbound authentication accepts an issuer", "issuer", p.Issuer, "audiences", p.Audiences)
	}
	// Fleet v2 F4: the Karmada control plane, when this hub has one (a Secret holding its
	// kubeconfig). Read uncached: the operator need not watch every Secret for one.
	var karmada *controller.KarmadaConnection
	if secret := os.Getenv("KARMADA_KUBECONFIG_SECRET"); secret != "" {
		karmada = &controller.KarmadaConnection{Reader: mgr.GetAPIReader(), Scheme: mgr.GetScheme(),
			Namespace: cmp.Or(os.Getenv("OPERATOR_NAMESPACE"), "agentidp-system"), SecretName: secret}
	}
	// operatorVersion is this build's release (the chart version), recorded on agents and, on a
	// member cluster, reported to the hub.
	operatorVersion := cmp.Or(os.Getenv("OPERATOR_VERSION"), "dev")
	// Fleet usage, both ways: a hub stores what members report of placed agents, a member reports
	// what it metered. Same nil-interface care as usageStoreIface below.
	var memberUsage controller.MemberUsageSink
	var hourlyUsage controller.HourlyUsageSource
	if usageStore != nil {
		memberUsage, hourlyUsage = usageStore, usageStore
	}
	if err := (&controller.ManagedAgentReconciler{
		Client:                   mgr.GetClient(),
		Scheme:                   mgr.GetScheme(),
		Karmada:                  karmada,
		MemberUsage:              memberUsage,
		OperatorVersion:          operatorVersion,
		RuntimeClassNames:        parseRuntimeClassNames(os.Getenv("SANDBOX_RUNTIME_CLASS_NAMES")),
		SnapshotStorageConfig:    os.Getenv("SANDBOX_SNAPSHOT_STORAGE_CONFIG"),
		TestModelBaseURLOverride: os.Getenv("TEST_MODEL_BASE_URL_OVERRIDE"),
		LiteLLM:                  liteLLMClient,
		LiteLLMBaseURL:           liteLLMBaseURL,
		GuardianImage:            os.Getenv("GUARDIAN_IMAGE"),
		DecisionLogURL:           decisionLogURL,
		GuardianDefaults: intuticshim.Defaults{
			PresidioAnalyzerURL:   os.Getenv("PRESIDIO_ANALYZER_URL"),
			PresidioAnonymizerURL: os.Getenv("PRESIDIO_ANONYMIZER_URL"),
			NemoShimURL:           os.Getenv("NEMO_SHIM_URL"),
		},
		GatewayName:             os.Getenv("AGENTGATEWAY_NAME"),
		GatewayNamespace:        os.Getenv("AGENTGATEWAY_NAMESPACE"),
		SessionRouterAddr:       os.Getenv("SESSION_ROUTER_ADDR"),
		InboundAuth:             inboundAuth,
		GatewayExtProcPodLabels: extProcPodLabels,
		SubstrateNamespace:      os.Getenv("SUBSTRATE_NAMESPACE"),
		Kagent:                  kagentOptions,
		Activity:                &controller.MeteringActivityProvider{Client: mgr.GetClient()},
		MaxConcurrentReconciles: managedAgentMaxConcurrentReconciles,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "managedagent")
		os.Exit(1)
	}
	// The telemetry-policies ConfigMap usage-ingest mounts and the collector configuration are
	// rendered from every ManagedAgent at once, on agent and TelemetryPolicy changes (see
	// TelemetryRenderReconciler's doc); collectorOptions is nil without metering.
	if err := (&controller.TelemetryRenderReconciler{
		Client: mgr.GetClient(), Applier: controller.NewApplier(mgr.GetClient(), mgr.GetScheme()), Collector: collectorOptions,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "telemetryrender")
		os.Exit(1)
	}
	apiServerEgress, err := netpolicy.APIServerEgressFromEnv(os.Getenv)
	if err != nil {
		setupLog.Error(err, "Invalid API server egress configuration")
		os.Exit(1)
	}
	if _, err := disco.ServerResourcesForGroupVersion("cilium.io/v2"); apiServerEgress.Mode == "cilium" && err != nil {
		setupLog.Error(err, "API server egress mode is cilium but no CiliumNetworkPolicy is served: "+
			"sandbox servers, endpoint pickers and runtime connectors fail to reconcile until "+
			"networkPolicy.apiServerEgress is mode cidr with the API server's endpoints")
	}
	efficiency, err := controller.EfficiencySettingsFromEnv(os.Getenv)
	if err != nil {
		setupLog.Error(err, "Invalid efficiency report configuration")
		os.Exit(1)
	}
	if err := (&controller.ModelPoolReconciler{
		Client:                mgr.GetClient(),
		Scheme:                mgr.GetScheme(),
		Applier:               controller.NewApplier(mgr.GetClient(), mgr.GetScheme()),
		RayServeImage:         os.Getenv("RAY_SERVE_IMAGE"),
		RayVersion:            os.Getenv("RAY_VERSION"),
		VLLMStandaloneImage:   os.Getenv("VLLM_STANDALONE_IMAGE"),
		SGLangStandaloneImage: os.Getenv("SGLANG_STANDALONE_IMAGE"),
		OllamaStandaloneImage: os.Getenv("OLLAMA_STANDALONE_IMAGE"),
		GPUAllocation:         os.Getenv("GPU_ALLOCATION"),
		AssignedIDs:           assignedIDs,
		LiteLLM:               liteLLMClient,
		StoreClientImage:      os.Getenv("OBJECT_STORE_CLIENT_IMAGE"),
		ModelStoreEndpoint:    os.Getenv("OBJECT_STORE_ENDPOINT"),
		ModelStoreRegion:      os.Getenv("OBJECT_STORE_REGION"),
		ModelStoreSecret:      os.Getenv("OBJECT_STORE_SECRET"),
		ModelStoreBucket:      os.Getenv("OBJECT_STORE_BUCKET"),
		ModelStoreProvider:    os.Getenv("OBJECT_STORE_PROVIDER"),
		VolcanoQueue:          os.Getenv("VOLCANO_QUEUE"),
		ServingScheduler:      os.Getenv("SERVING_SCHEDULER"),
		KAIDefaultQueue:       os.Getenv("KAI_DEFAULT_QUEUE"),
		KAIGPUSharingMode:     os.Getenv("KAI_GPU_SHARING_MODE"),
		GatewayName:           os.Getenv("AGENTGATEWAY_NAME"),
		GatewayNamespace:      os.Getenv("AGENTGATEWAY_NAMESPACE"),
		EndpointPickerImage:   os.Getenv("ENDPOINT_PICKER_IMAGE"),
		AIBrixRuntimeImage:    os.Getenv("AIBRIX_RUNTIME_IMAGE"),
		AIBrixNamespace:       os.Getenv("AIBRIX_NAMESPACE"),
		KubeRayNamespace:      os.Getenv("KUBERAY_NAMESPACE"),
		PDSidecarImage:        os.Getenv("PD_SIDECAR_IMAGE"),
		PrometheusAddress:     os.Getenv("PROMETHEUS_ADDRESS"),
		PrometheusNamespace:   os.Getenv("PROMETHEUS_NAMESPACE"),
		KEDAHTTPNamespace:     os.Getenv("KEDA_HTTP_NAMESPACE"),
		EfficiencyEnabled:     efficiency.Enabled,
		APIServerEgress:       apiServerEgress,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "modelpool")
		os.Exit(1)
	}
	// pipelineRunner submits/polls/cancels Argo Workflow runs. Constructed unconditionally
	// (unlike liteLLMClient, which is nil until LITELLM_BASE_URL is set): it only talks to
	// the Kubernetes API, not an external service, so there is no startup-time dependency
	// to gate on — a cluster missing Argo's CRDs simply fails the specific ModelArtifact/
	// ModelBuild's own reconcile (surfaced on that object's conditions), not the manager's
	// startup, matching this operator's "start degraded, not crashed" posture (M2).
	pipelineRunner := &argopipeline.Runner{Client: mgr.GetClient(), Namespace: os.Getenv("PIPELINES_NAMESPACE"),
		InstanceID: os.Getenv("ARGO_INSTANCE_ID")}
	if err := (&controller.ModelArtifactReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
		Runner: pipelineRunner,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "modelartifact")
		os.Exit(1)
	}
	if err := (&controller.ModelBuildReconciler{
		Client:            mgr.GetClient(),
		Scheme:            mgr.GetScheme(),
		Runner:            pipelineRunner,
		KueueEnabled:      os.Getenv("KUEUE_ENABLED") == "true",
		DefaultKueueQueue: os.Getenv("DEFAULT_KUEUE_QUEUE"),
		Bucket:            os.Getenv("OBJECT_STORE_BUCKET"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "modelbuild")
		os.Exit(1)
	}
	if err := (&controller.ProviderPolicyReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "providerpolicy")
		os.Exit(1)
	}
	var usageStoreIface controller.UsageStore
	if usageStore != nil {
		usageStoreIface = usageStore
	}
	if err := (&controller.AgentSessionReconciler{
		Client:     mgr.GetClient(),
		Scheme:     mgr.GetScheme(),
		UsageStore: usageStoreIface,
		// M5b: per-session SandboxClaims for sandbox.scope=session agents.
		Applier: controller.NewApplier(mgr.GetClient(), mgr.GetScheme()),
		// Item 3: one kagent 1.0 Session per AgentSession, on the v1alpha3 path only.
		Instances: instanceBroker,
		Kagent:    kagentOptions,
		// S4: one LiteLLM virtual key per session on that path, the A2A bearer the router sends.
		LiteLLM: liteLLMClient,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "agentsession")
		os.Exit(1)
	}
	// M22: same nil-interface care as usageStoreIface above — a nil *metering.Store stored in
	// the interface would be non-nil and panic on first use instead of degrading to PartialData.
	var agentCardUsage controller.AgentCardUsageStore
	if usageStore != nil {
		agentCardUsage = usageStore
	}
	if err := (&controller.AgentCardReconciler{
		Client:     mgr.GetClient(),
		Scheme:     mgr.GetScheme(),
		UsageStore: agentCardUsage,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "agentcard")
		os.Exit(1)
	}
	// Row 3: the operator's own meter — sandbox_seconds per running sandbox per minute — is
	// written straight into usage_events by the leader.
	if usageStore != nil && platformAPI != nil {
		platformAPI.Store = usageStore
	}
	if usageStore != nil {
		if err := mgr.Add(&controller.SandboxMeter{Client: mgr.GetClient(), Store: usageStore, Substrate: substrateAPI,
			Mapper: mgr.GetRESTMapper()}); err != nil {
			setupLog.Error(err, "Failed to add the sandbox meter")
			os.Exit(1)
		}
	}
	// M24: behavioral anomaly detection reads usage_events, so it runs only with metering.
	if usageStore != nil {
		if err := (&controller.AnalyticsReconciler{
			Client: mgr.GetClient(),
			Scheme: mgr.GetScheme(),
			Store:  usageStore,
			// GetEventRecorderFor is deprecated in favour of GetEventRecorder, but that returns
			// client-go's events.EventRecorder — a different interface whose Eventf takes a
			// regarding/related object pair and an action string. Every Recorder call in these
			// controllers would have to change with it, so the migration is its own change, not
			// a lint fix. controller-runtime still implements and tests this path.
			Recorder: mgr.GetEventRecorderFor("agent-idp-analytics"), //nolint:staticcheck // see above
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create controller", "controller", "analytics")
			os.Exit(1)
		}
	} else {
		setupLog.Info("usage-postgres not configured: behavioral analytics (M24) disabled")
	}
	pipelinesNamespace := os.Getenv("PIPELINES_NAMESPACE")
	if pipelinesNamespace == "" {
		pipelinesNamespace = argopipeline.DefaultNamespace
	}
	// Workspace onboarding: namespace label, ResourceQuota from the Tenant, and on kagent 1.0 the
	// namespace's Substrate WorkerPool + credential-policy entry (see WorkspaceReconciler's doc).
	workerReplicas, _ := strconv.ParseInt(envOr("KAGENT_WORKER_REPLICAS", "1"), 10, 64)
	if err := (&controller.WorkspaceReconciler{
		Client:  mgr.GetClient(),
		Scheme:  mgr.GetScheme(),
		Applier: controller.NewApplier(mgr.GetClient(), mgr.GetScheme()),
		Kagent:  kagentOptions,
		Substrate: controller.SubstrateOptions{
			Namespace:                 os.Getenv("SUBSTRATE_NAMESPACE"),
			WorkerReplicas:            workerReplicas,
			RestartCredentialProvider: os.Getenv("SUBSTRATE_RESTART_CREDENTIAL_PROVIDER") != "false",
			WorkerSCCRole:             os.Getenv("SUBSTRATE_WORKER_SCC_ROLE"),
		},
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "workspace")
		os.Exit(1)
	}
	// M66: tenants get a KAI Queue under KAI_PARENT_QUEUE only when serving pods go to KAI.
	kaiParentQueue := ""
	if os.Getenv("SERVING_SCHEDULER") == kai.ServingSchedulerKAI {
		kaiParentQueue = os.Getenv("KAI_PARENT_QUEUE")
	}
	if err := (&controller.TenantReconciler{
		Client:                mgr.GetClient(),
		Scheme:                mgr.GetScheme(),
		LiteLLM:               liteLLMClient,
		Applier:               controller.NewApplier(mgr.GetClient(), mgr.GetScheme()),
		KueueEnabled:          os.Getenv("KUEUE_ENABLED") == "true",
		KueueFlavorName:       os.Getenv("KUEUE_FLAVOR_NAME"),
		KAIParentQueue:        kaiParentQueue,
		MultiKueueCheck:       os.Getenv("KUEUE_MULTIKUEUE_CHECK"),
		MultiKueueWorkerQueue: os.Getenv("KUEUE_MULTIKUEUE_WORKER_QUEUE"),
		Karmada:               karmada,
		PipelinesNamespace:    pipelinesNamespace,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "tenant")
		os.Exit(1)
	}
	// Fleet v2: the hub's record of each member cluster (F1), and on a member cluster the reporter
	// that sends its placed agents' full status to the hub (F3).
	operatorNamespace := cmp.Or(os.Getenv("OPERATOR_NAMESPACE"), "agentidp-system")
	if err := (&controller.FleetClusterReconciler{
		Client:          mgr.GetClient(),
		Scheme:          mgr.GetScheme(),
		Recorder:        mgr.GetEventRecorderFor("fleetcluster-controller"), //nolint:staticcheck // see the analytics recorder above
		SystemNamespace: operatorNamespace,
		Karmada:         karmada,
		// By default a member must run at least the hub's own version.
		MinOperatorVersion: cmp.Or(os.Getenv("FLEET_MIN_OPERATOR_VERSION"), operatorVersion),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "fleetcluster")
		os.Exit(1)
	}
	var fleetReporter *controller.FleetReporterReconciler
	if os.Getenv("FLEET_SPOKE") == "true" {
		fleetReporter = &controller.FleetReporterReconciler{
			Client:    mgr.GetClient(),
			Scheme:    mgr.GetScheme(),
			Namespace: operatorNamespace,
			Version:   operatorVersion,
			Usage:     hourlyUsage,
		}
		if err := fleetReporter.SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create controller", "controller", "fleetreporter")
			os.Exit(1)
		}
	}
	if efficiency.Enabled {
		evaluator := &controller.EfficiencyEvaluator{
			Client:    mgr.GetClient(),
			Reader:    mgr.GetAPIReader(),
			Recorder:  mgr.GetEventRecorderFor("efficiency-evaluator"), //nolint:staticcheck // see the analytics recorder above
			Namespace: operatorNamespace,
			Settings:  efficiency,
		}
		if fleetReporter != nil {
			evaluator.Mirror = fleetReporter.MirrorEfficiencyReports
		}
		// Same nil-interface care as usageStoreIface above: a source that is not configured stays nil.
		if efficiency.PrometheusAddress != "" {
			if evaluator.Utilization, err = promq.New(efficiency.PrometheusAddress); err != nil {
				setupLog.Error(err, "Invalid efficiency report configuration")
				os.Exit(1)
			}
		}
		if efficiency.CostProvider != "" {
			if evaluator.Costs, err = costsource.New(efficiency.CostProvider, efficiency.CostAddress); err != nil {
				setupLog.Error(err, "Invalid efficiency report configuration")
				os.Exit(1)
			}
		}
		if usageStore != nil {
			evaluator.Usage = usageStore
		}
		if liteLLMClient != nil {
			evaluator.Prices = liteLLMClient
			evaluator.StandaloneToZero = os.Getenv("KEDA_HTTP_NAMESPACE") != ""
		}
		if err := mgr.Add(evaluator); err != nil {
			setupLog.Error(err, "Failed to add the efficiency evaluator")
			os.Exit(1)
		}
	}
	if err := (&controller.ToolBindingReconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		GatewayName:      os.Getenv("AGENTGATEWAY_NAME"),
		GatewayNamespace: os.Getenv("AGENTGATEWAY_NAMESPACE"),
		KagentAPI:        kagentAPI,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "toolbinding")
		os.Exit(1)
	}
	if err := (&controller.ApprovalRequestReconciler{
		Client:   mgr.GetClient(),
		Recorder: mgr.GetEventRecorderFor("approvalrequest-controller"), //nolint:staticcheck // see the analytics recorder above
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "approvalrequest")
		os.Exit(1)
	}
	if err := (&controller.MemoryBindingReconciler{
		Client:                    mgr.GetClient(),
		Scheme:                    mgr.GetScheme(),
		MemoryMCPServiceName:      os.Getenv("MEMORY_MCP_SERVICE_NAME"),
		MemoryMCPServiceNamespace: os.Getenv("MEMORY_MCP_NAMESPACE"),
		KagentAPI:                 kagentAPI,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "memorybinding")
		os.Exit(1)
	}
	// Row 6: PipelineBinding — templates and a one-shot onboarding run for trigger reconciler,
	// an EventSource + Sensor per binding for trigger argo-events.
	if err := (&controller.PipelineBindingReconciler{
		Client:               mgr.GetClient(),
		Scheme:               mgr.GetScheme(),
		Applier:              controller.NewApplier(mgr.GetClient(), mgr.GetScheme()),
		Runner:               pipelineRunner,
		PipelinesNamespace:   pipelinesNamespace,
		SensorServiceAccount: envOr("ARGO_EVENTS_SENSOR_SERVICE_ACCOUNT", controller.DefaultSensorServiceAccount),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "pipelinebinding")
		os.Exit(1)
	}
	if err := (&controller.AgentWorkflowReconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		Runner:           pipelineRunner,
		UsageStore:       usageStoreIface,
		A2ACallerImage:   os.Getenv("A2ACALLER_IMAGE"),
		GatewayName:      os.Getenv("AGENTGATEWAY_NAME"),
		GatewayNamespace: os.Getenv("AGENTGATEWAY_NAMESPACE"),
		GatewayAudience:  os.Getenv("GATEWAY_AUTH_AUDIENCE"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "agentworkflow")
		os.Exit(1)
	}
	if err := (&controller.RuntimeConnectorReconciler{
		Client:           mgr.GetClient(),
		Applier:          controller.NewApplier(mgr.GetClient(), mgr.GetScheme()),
		Image:            os.Getenv("CONNECTOR_IMAGE"),
		GatewayName:      os.Getenv("AGENTGATEWAY_NAME"),
		GatewayNamespace: os.Getenv("AGENTGATEWAY_NAMESPACE"),
		GatewayAudience:  os.Getenv("GATEWAY_AUTH_AUDIENCE"),
		APIServerEgress:  apiServerEgress,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "runtimeconnector")
		os.Exit(1)
	}
	if err := (&controller.SandboxServiceReconciler{
		Client:             mgr.GetClient(),
		Applier:            controller.NewApplier(mgr.GetClient(), mgr.GetScheme()),
		Image:              os.Getenv("SANDBOX_SERVER_IMAGE"),
		ExecImage:          os.Getenv("SANDBOX_EXEC_IMAGE"),
		NATSImage:          os.Getenv("SANDBOX_NATS_IMAGE"),
		GatewayName:        os.Getenv("AGENTGATEWAY_NAME"),
		GatewayNamespace:   os.Getenv("AGENTGATEWAY_NAMESPACE"),
		APIServerEgress:    apiServerEgress,
		Substrate:          substrateAPI,
		Relay:              substrateRelay,
		Kagent:             kagentOptions,
		SubstrateExecImage: os.Getenv("SANDBOX_EXEC_SUBSTRATE_IMAGE"),
		AssignedIDs:        assignedIDs,
		RuntimeClassNames:  parseRuntimeClassNames(os.Getenv("SANDBOX_RUNTIME_CLASS_NAMES")),
		Mapper:             mgr.GetRESTMapper(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "sandboxservice")
		os.Exit(1)
	}
	// nolint:goconst
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		if err := webhookv1beta1.SetupManagedAgentWebhookWithManagerFor(mgr, webhookv1beta1.ManagedAgentWebhookOptions{
			GatewayEnabled: os.Getenv("AGENTGATEWAY_NAME") != ""}); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "ManagedAgent")
			os.Exit(1)
		}
	}
	// nolint:goconst
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		if err := webhookv1beta1.SetupModelRouteWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "ModelRoute")
			os.Exit(1)
		}
	}
	// nolint:goconst
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		if err := webhookv1beta1.SetupModelPoolWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "ModelPool")
			os.Exit(1)
		}
	}
	// nolint:goconst
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		if err := webhookv1beta1.SetupTelemetryPolicyWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "TelemetryPolicy")
			os.Exit(1)
		}
	}
	// nolint:goconst
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		// The ext-proc records the verdicts service accounts send on their tasks; the webhook
		// checks each one's own rights (GATEWAY_EXTPROC_SERVICE_ACCOUNT, its username).
		if err := webhookv1beta1.SetupApprovalRequestStatusWebhookWithManager(mgr, os.Getenv("GATEWAY_EXTPROC_SERVICE_ACCOUNT")); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "ApprovalRequest")
			os.Exit(1)
		}
	}
	// nolint:goconst
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		if err := webhookv1beta1.SetupAgentWorkflowWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "AgentWorkflow")
			os.Exit(1)
		}
		if err := webhookv1beta1.SetupRuntimeConnectorWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "RuntimeConnector")
			os.Exit(1)
		}
	}
	// nolint:goconst
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		if err := webhookv1beta1.SetupMemoryBindingWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "MemoryBinding")
			os.Exit(1)
		}
	}
	// nolint:goconst
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		if err := webhookv1beta1.SetupFleetClusterWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "FleetCluster")
			os.Exit(1)
		}
		webhookv1beta1.SetupDecodableWebhookWithManager(mgr)
	}
	if err := (&controller.SandboxClassReconciler{
		Client: mgr.GetClient(),
		Reader: mgr.GetAPIReader(),
		Mapper: mgr.GetRESTMapper(),
		Kagent: kagentOptions,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "sandboxclass")
		os.Exit(1)
	}
	if err := (&controller.PlatformInventoryReconciler{
		Client:               mgr.GetClient(),
		Mapper:               mgr.GetRESTMapper(),
		Reader:               mgr.GetAPIReader(),
		AcceleratorInventory: efficiency.Enabled,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "platforminventory")
		os.Exit(1)
	}
	if err := (&controller.ServingClassReconciler{
		Client: mgr.GetClient(),
		Mapper: mgr.GetRESTMapper(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "servingclass")
		os.Exit(1)
	}
	if err := (&controller.PipelineClassReconciler{
		Client:            mgr.GetClient(),
		Mapper:            mgr.GetRESTMapper(),
		Applier:           controller.NewApplier(mgr.GetClient(), mgr.GetScheme()),
		KueueEnabled:      os.Getenv("KUEUE_ENABLED") == "true",
		DefaultKueueQueue: os.Getenv("DEFAULT_KUEUE_QUEUE"),
		MultiKueueCheck:   os.Getenv("KUEUE_MULTIKUEUE_CHECK"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "pipelineclass")
		os.Exit(1)
	}
	if err := (&controller.EvalRunReconciler{
		Client:      mgr.GetClient(),
		Scheme:      mgr.GetScheme(),
		RunnerImage: os.Getenv("HARBOR_RUNNER_IMAGE"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "evalrun")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}

	if usageStore != nil {
		defer func() { _ = usageStore.Close() }()
	}

	setupLog.Info("Starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "Failed to run manager")
		os.Exit(1)
	}
}

// envOr returns the environment variable name, or fallback when it is unset or empty.
func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

// parseRuntimeClassNames reads SANDBOX_RUNTIME_CLASS_NAMES, "runtime=RuntimeClass[,...]" (e.g.
// "gvisor=agentidp-dev-runc"); malformed entries are ignored.
func parseRuntimeClassNames(v string) map[string]string {
	out := map[string]string{}
	for kv := range strings.SplitSeq(v, ",") {
		if k, val, ok := strings.Cut(strings.TrimSpace(kv), "="); ok && k != "" && val != "" {
			out[k] = val
		}
	}
	return out
}

// dialSubstrate dials Agent Substrate's API with this pod's certificate when one is mounted (the
// chart mounts it when Substrate is installed, and the install makes this identity a bootstrap
// owner and a router client); nil when none is.
func dialSubstrate() (ateapipb.ControlClient, *tls.Config) {
	if _, err := os.Stat(substrate.ClientCertFile); err != nil {
		return nil, nil
	}
	cfg, err := substrate.TLSConfig(substrate.ClientCertFile, substrate.CAFile)
	if err != nil {
		setupLog.Error(err, "Could not read Agent Substrate's credentials")
		os.Exit(1)
	}
	api, _, err := substrate.Dial(cmp.Or(os.Getenv("SUBSTRATE_API_ENDPOINT"), substrate.DefaultAPIEndpoint), cfg, "")
	if err != nil {
		setupLog.Error(err, "Could not dial Agent Substrate's API")
		os.Exit(1)
	}
	return api, cfg
}

// addSubstrateRelay adds the relay to Substrate's router, serving at addr, and answers its port.
func addSubstrateRelay(mgr ctrl.Manager, api ateapipb.ControlClient, cfg *tls.Config, addr string) int {
	_, port, err := net.SplitHostPort(addr)
	portNum, perr := strconv.Atoi(port)
	router, uerr := url.Parse(cmp.Or(os.Getenv("SUBSTRATE_ROUTER_URL"), substrate.DefaultRouterURL))
	if err = errors.Join(err, perr, uerr); err != nil {
		setupLog.Error(err, "Invalid Substrate relay settings")
		os.Exit(1)
	}
	if err := mgr.Add(&controller.SubstrateRelay{Client: mgr.GetClient(), API: api, Addr: addr, Router: router, TLS: cfg}); err != nil {
		setupLog.Error(err, "Could not add the Substrate relay")
		os.Exit(1)
	}
	return portNum
}

// runSubstrateRelay is --substrate-relay-only: the relay alone, as the operator's identity, in its
// own Deployment, so sandbox traffic and the operator's restarts do not touch each other.
func runSubstrateRelay(mgr ctrl.Manager, addr string) {
	api, cfg := dialSubstrate()
	if api == nil || addr == "0" {
		setupLog.Error(errors.New("no Substrate credentials or no --substrate-relay-bind-address"), "Cannot serve the Substrate relay")
		os.Exit(1)
	}
	addSubstrateRelay(mgr, api, cfg, addr)
	if err := errors.Join(mgr.AddHealthzCheck("healthz", healthz.Ping), mgr.AddReadyzCheck("readyz", healthz.Ping)); err != nil {
		setupLog.Error(err, "Failed to set up health checks")
		os.Exit(1)
	}
	setupLog.Info("Starting the Substrate relay")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "Failed to run the Substrate relay")
		os.Exit(1)
	}
}

// setupSubstrate dials Agent Substrate's API for the operator, labels its namespace for the API,
// adds the atespace sweeper, and answers where sandbox servers reach the relay: one served in this
// process (relayAddr), or the relay Deployment's Service (relayPort).
func setupSubstrate(mgr ctrl.Manager, relayAddr string, relayPort int) (ateapipb.ControlClient, controller.SubstrateRelayOptions) {
	api, cfg := dialSubstrate()
	if api == nil {
		return nil, controller.SubstrateRelayOptions{}
	}
	ns := cmp.Or(os.Getenv("OPERATOR_NAMESPACE"), "agentidp-system")
	// ate-system's NetworkPolicy admits ate-api callers only from namespaces carrying this label.
	direct, err := client.New(mgr.GetConfig(), client.Options{})
	if err == nil {
		patch := []byte(`{"metadata":{"labels":{"` + substrate.APIAccessLabel + `":"true"}}}`)
		err = direct.Patch(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, client.RawPatch(types.MergePatchType, patch))
	}
	if err != nil {
		setupLog.Error(err, "Could not label the operator's namespace for Agent Substrate's API", "label", substrate.APIAccessLabel)
		os.Exit(1)
	}
	if err := mgr.Add(&controller.AtespaceSweeper{Client: mgr.GetClient(), API: api}); err != nil {
		setupLog.Error(err, "Could not add the atespace sweeper")
		os.Exit(1)
	}
	if relayAddr != "0" {
		relayPort = addSubstrateRelay(mgr, api, cfg, relayAddr)
	}
	if relayPort == 0 {
		return api, controller.SubstrateRelayOptions{}
	}
	return api, controller.SubstrateRelayOptions{Namespace: ns, Port: int32(relayPort),
		URL: fmt.Sprintf("http://agentidp-substrate-relay.%s.svc.cluster.local:%d", ns, relayPort)}
}
