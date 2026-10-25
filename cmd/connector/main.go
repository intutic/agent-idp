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

// Command connector runs one RuntimeConnector (api/v1beta1/runtimeconnector_types.go): the
// operator renders it as a Deployment with this configuration in its environment.
//
//	CONNECTOR_CONFIG      the connector, as JSON (Config)
//	CONNECTOR_TOKEN       its credential at the product (from the credentialsSecretRef Secret)
//	GATEWAY_TOKEN_FILE    the projected service-account token the gateway requires
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/connector"
	"github.com/intutic/agent-idp/pkg/connector/multica"
)

// Config is CONNECTOR_CONFIG.
type Config struct {
	Type        platformv1beta1.RuntimeConnectorType `json:"type"`
	Namespace   string                               `json:"namespace"`
	Name        string                               `json:"name"`
	Endpoint    string                               `json:"endpoint"`
	WorkspaceID string                               `json:"workspaceID"`
	DaemonID    string                               `json:"daemonID"`
	Runtimes    []multica.Runtime                    `json:"runtimes"`
	Concurrency int                                  `json:"concurrency"`
	// AllowRemoteMCP hands a task's remote MCP servers to its turn.
	AllowRemoteMCP bool `json:"allowRemoteMCP,omitempty"`
}

func loadConfig(getenv func(string) string) (Config, string, string, error) {
	var cfg Config
	if err := json.Unmarshal([]byte(getenv("CONNECTOR_CONFIG")), &cfg); err != nil {
		return cfg, "", "", fmt.Errorf("CONNECTOR_CONFIG: %w", err)
	}
	token, tokenFile := getenv("CONNECTOR_TOKEN"), getenv("GATEWAY_TOKEN_FILE")
	switch {
	case cfg.Type != platformv1beta1.RuntimeConnectorMultica:
		return cfg, "", "", fmt.Errorf("CONNECTOR_CONFIG: type %q is not one this connector serves", cfg.Type)
	case cfg.Namespace == "" || cfg.Name == "" || cfg.Endpoint == "" || cfg.WorkspaceID == "" || cfg.DaemonID == "":
		return cfg, "", "", errors.New("CONNECTOR_CONFIG needs namespace, name, endpoint, workspaceID and daemonID")
	case len(cfg.Runtimes) == 0:
		return cfg, "", "", errors.New("CONNECTOR_CONFIG lists no runtimes")
	case token == "":
		return cfg, "", "", errors.New("CONNECTOR_TOKEN is empty")
	case tokenFile == "":
		return cfg, "", "", errors.New("GATEWAY_TOKEN_FILE is empty")
	}
	for _, r := range cfg.Runtimes {
		if r.Name == "" || r.Agent == "" || r.Endpoint == "" {
			return cfg, "", "", fmt.Errorf("CONNECTOR_CONFIG: runtime %+v needs a name, an agent and its endpoint", r)
		}
	}
	return cfg, token, tokenFile, nil
}

// turns adapts connector.Turns to multica.Turns.
type turns struct{ *connector.Turns }

func (t turns) Start(ctx context.Context, endpoint, contextID, text string, data map[string]any) (multica.Turn, error) {
	turn, err := t.Turns.Start(ctx, endpoint, contextID, text, data)
	if err != nil {
		return nil, err
	}
	return turn, nil
}

// reporter adapts connector.Status to multica.Reporter.
type reporter struct{ *connector.Status }

func (r reporter) Registered(ctx context.Context, rts []multica.RegisteredRuntime, err error) {
	out := make([]platformv1beta1.ConnectorRuntimeStatus, 0, len(rts))
	for _, rt := range rts {
		out = append(out, platformv1beta1.ConnectorRuntimeStatus{Name: rt.Name, ID: rt.ID})
	}
	r.Status.Registered(ctx, out, err)
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("connector", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, token, tokenFile, err := loadConfig(os.Getenv)
	if err != nil {
		return err
	}
	scheme := runtime.NewScheme()
	if err := platformv1beta1.AddToScheme(scheme); err != nil {
		return err
	}
	restCfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	kube, err := client.New(restCfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	log = log.With("connector", cfg.Namespace+"/"+cfg.Name)
	status := &connector.Status{Client: kube, Namespace: cfg.Namespace, Name: cfg.Name, Log: log}
	c := &multica.Connector{
		API:   &multica.Client{BaseURL: cfg.Endpoint, Token: token, HTTP: &http.Client{Timeout: 30 * time.Second}},
		Turns: turns{&connector.Turns{TokenFile: tokenFile}},
		Usage: func(ctx context.Context, agent, contextID string) (int64, int64, error) {
			u, err := connector.SessionUsage(ctx, kube, cfg.Namespace, agent, contextID)
			return u.TokensIn, u.TokensOut, err
		},
		Out:         reporter{status},
		Log:         log,
		DaemonID:    cfg.DaemonID,
		WorkspaceID: cfg.WorkspaceID,
		DeviceName:  "agentidp " + cfg.Namespace + "/" + cfg.Name,
		Runtimes:    cfg.Runtimes,
		Concurrency: cfg.Concurrency,

		AllowRemoteMCP: cfg.AllowRemoteMCP,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	return c.Run(ctx)
}
