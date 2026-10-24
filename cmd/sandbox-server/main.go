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

// Command sandbox-server serves one SandboxService (pkg/sandboxserver): the operator renders it
// as a Deployment with this configuration in its environment.
//
//	SANDBOX_NAMESPACE      the namespace its sandboxes run in (its own)
//	SANDBOX_SERVICE        the SandboxService's name
//	SANDBOX_WARM_POOL      the SandboxWarmPool its claims are made from
//	SANDBOX_TENANT         the TrueForge tenant it serves
//	SANDBOX_MAX            how many sandboxes may run at once
//	SANDBOX_IDLE_TTL       a sandbox's idle lifetime, in seconds
//	SANDBOX_MAX_UPLOAD     the largest file an upload may carry, in bytes
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/intutic/agent-idp/pkg/sandboxserver"
)

func intEnv(name string) (int, error) {
	n, err := strconv.Atoi(os.Getenv(name))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer, not %q", name, os.Getenv(name))
	}
	return n, nil
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("sandbox-server", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	ns, svc, pool, tenant := os.Getenv("SANDBOX_NAMESPACE"), os.Getenv("SANDBOX_SERVICE"), os.Getenv("SANDBOX_WARM_POOL"), os.Getenv("SANDBOX_TENANT")
	if ns == "" || svc == "" || pool == "" || tenant == "" {
		return errors.New("SANDBOX_NAMESPACE, SANDBOX_SERVICE, SANDBOX_WARM_POOL and SANDBOX_TENANT must be set")
	}
	maxSandboxes, err := intEnv("SANDBOX_MAX")
	if err != nil {
		return err
	}
	ttl, err := intEnv("SANDBOX_IDLE_TTL")
	if err != nil {
		return err
	}
	maxUpload, err := intEnv("SANDBOX_MAX_UPLOAD")
	if err != nil {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		return err
	}
	kube, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	s := &sandboxserver.Server{
		Kube: kube, Exec: &sandboxserver.PodExec{Config: cfg, Client: cs}, Log: log.With("sandboxService", ns+"/"+svc),
		Namespace: ns, Service: svc, WarmPool: pool, Tenant: tenant, MaxSandboxes: maxSandboxes,
		IdleTTL: time.Duration(ttl) * time.Second, MaxUpload: int64(maxUpload),
	}
	srv := &http.Server{Addr: ":8080", Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = srv.Shutdown(shut)
	}()
	log.Info("serving", "addr", srv.Addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
