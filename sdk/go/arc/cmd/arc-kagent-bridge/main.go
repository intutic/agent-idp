// Command arc-kagent-bridge runs an Agent Runtime Contract harness as a kagent 1.0 byo runtime.
//
// kagent's byo Harness runs its image as a Substrate actor that must serve A2A v1.0 gRPC on
// :80 with readiness on :8081, record every task in the kagent controller's task store, take
// its configuration from KAGENT_CONFIG_JSON, and never hold a model credential. An Agent Runtime
// Contract harness serves A2A JSON-RPC on 8080 and reads AGENTIDP_* and TOOL_* variables. The
// bridge is the actor's entrypoint and sits between them:
//
//	arc-kagent-bridge [-port 80] -- <harness command...>
//
// It maps kagent's config to the contract's environment and starts the harness on
// 127.0.0.1:8080, starting it again if it dies (supervisor.go); runs a model proxy on localhost that the harness is told is its model, which
// adds the bearer each A2A call arrived with (the session's own key under apiKeyPassthrough);
// and, once the harness answers, serves kagent's side with kagent's own runtime app
// (github.com/kagent-dev/kagent/go/adk/pkg/app: gRPC and readiness, the task store), handing
// each turn to the harness. The bridge exits when the harness crash-loops.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	a2atype "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/kagent-dev/kagent/go/adk/pkg/app"
)

const harnessPort = 8080

func main() {
	port := flag.String("port", "80", "port kagent's gateway calls the runtime on")
	ready := flag.Duration("harness-ready-timeout", 2*time.Minute, "how long the harness may take to answer its agent card")
	flag.Parse()
	command := flag.Args()
	if len(command) == 0 {
		log.Fatal("arc-kagent-bridge: no harness command (arc-kagent-bridge [flags] -- <command...>)")
	}
	if err := run(*port, *ready, command); err != nil {
		log.Fatalf("arc-kagent-bridge: %v", err)
	}
}

func run(port string, readyTimeout time.Duration, command []string) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	model, err := readModel(cfg)
	if err != nil {
		return err
	}
	var card a2atype.AgentCard
	if raw := os.Getenv("KAGENT_AGENT_CARD_JSON"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &card); err != nil {
			return fmt.Errorf("parsing KAGENT_AGENT_CARD_JSON: %w", err)
		}
	}

	keys := &bearers{}
	proxy, err := modelProxy(model, keys)
	if err != nil {
		return err
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("model proxy listener: %w", err)
	}
	go func() { _ = http.Serve(lis, proxy) }() //nolint:gosec // localhost only
	proxyURL := "http://" + lis.Addr().String()

	harnessURL := fmt.Sprintf("http://127.0.0.1:%d/", harnessPort)
	sup := newSupervisor(command, harnessEnv(cfg, model, proxyURL, harnessPort, os.Environ(), os.Getenv), harnessURL, readyTimeout)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go forwardSignals(sup)
	firstReady := make(chan struct{})
	supervised := make(chan error, 1)
	go func() { supervised <- sup.run(ctx, firstReady) }()
	select {
	case err := <-supervised:
		return err
	case <-firstReady:
	}
	log.Printf("arc-kagent-bridge: harness %v ready on %s (model %q at %s), serving kagent on :%s", command, harnessURL, model.Name, model.Root, port)

	if card.Name == "" {
		card.Name = "arc-kagent-bridge"
	}
	turns := newExecutor(harnessURL, keys)
	turns.sup = sup
	// From alpha5 the runtime app keeps kagent's task store over the control plane's gRPC API, at
	// the address kagent compiles into the config's runtime block (its byo example reads the same).
	runtime := cfg.GetRuntime()
	if runtime == nil {
		return fmt.Errorf("KAGENT_CONFIG_JSON has no runtime block (kagent 1.0.0-alpha5 or later compiles one)")
	}
	application, err := app.New(app.AppConfig{AgentCard: card, Port: port, AppName: card.Name,
		ControlPlaneURL: runtime.GetControlPlaneUrl(), MaxContentLength: runtime.MaxContentLength}, turns)
	if err != nil {
		return fmt.Errorf("kagent runtime app: %w", err)
	}
	served := make(chan error, 1)
	go func() { served <- application.Run() }()
	select {
	case err := <-supervised:
		return err
	case err := <-served:
		return err
	}
}

func forwardSignals(sup *supervisor) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	for s := range sig {
		sup.signal(s)
	}
}
