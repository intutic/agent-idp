// Command harness-echo is the reference harness for the Agent Runtime Contract
// (docs/spec/agent-runtime-contract.md), written on the Go SDK (sdk/go/arc): the smallest
// harness that exercises everything the platform gives one.
//
// Each message is one conversation turn: the system message, the contextId's earlier turns
// and the prompt go to the model at AGENTIDP_MODEL_BASE_URL, with the x-agentidp-session header
// the platform sent, and with the agent's bound tools offered; the tool calls the model makes
// run against the bound MCP servers and UTCP manuals, and the model's answer is the reply. The
// SDK serves A2A v1.0 and v0.3 JSON-RPC on :8080 (and gRPC when ARC_GRPC_PORT is set), and the
// card lists each bound tool as a skill.
//
// Every reply's metadata carries the pod that served it ("servedBy", the hostname: how the
// per-session sandbox gate tells two sessions' pods apart) and in-process state ("bootID",
// "handled"): a snapshot-restored process keeps both, a fresh one starts over, which is the
// in-band proof of a memory-preserving pause.
//
// ECHO_DEBUG_ENV (a comma-separated list of variable names) adds GET /debug/env, serving the
// process's arguments and those variables only: how a test sees what spec.harness.command,
// args and env delivered. ECHO_DEBUG_HEADERS=1 adds the names (never the values) of the
// headers each call arrived with to the reply's metadata ("headers"): how a test sees that the
// platform kept a caller's credential from the harness.
package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/intutic/agent-idp/sdk/go/arc"
)

var (
	bootID  = newID()
	handled atomic.Int64
)

func main() {
	rt := arc.FromEnv("")
	debugHeaders := os.Getenv("ECHO_DEBUG_HEADERS") == "1"
	agent := arc.Agent{
		Name:        "harness-echo",
		Description: "Agent-IDP reference harness: answers each message with the agent's model, calling its bound tools.",
		Version:     "0.2.0",
		// Its own skill, beside one per bound tool: what an External agent's card brings the
		// platform's (M35).
		Skills: []a2a.AgentSkill{{ID: "answer", Name: "Answer", Description: "Answers a message with the agent's model.", Tags: []string{"chat"}}},
		Reply: func(ctx context.Context, turn arc.Turn) (arc.Reply, error) {
			var msgs []arc.ChatMessage
			if rt.SystemMessage != "" {
				msgs = append(msgs, arc.ChatMessage{Role: "system", Content: rt.SystemMessage})
			}
			msgs = append(msgs, turn.History...)
			msgs = append(msgs, arc.ChatMessage{Role: "user", Content: turn.Prompt})
			text, err := rt.Chat(ctx, msgs, turn.SessionID, rt.BoundTools(ctx))
			if err != nil {
				return arc.Reply{}, fmt.Errorf("model call failed: %w", err)
			}
			metadata := map[string]any{"servedBy": hostname(), "bootID": bootID, "handled": strconv.FormatInt(handled.Add(1), 10)}
			if debugHeaders {
				names := make([]string, 0, len(turn.Headers))
				for name := range turn.Headers {
					names = append(names, name)
				}
				sort.Strings(names)
				metadata["headers"] = names
			}
			return arc.Reply{Text: text, Metadata: metadata}, nil
		},
	}
	srv := arc.NewServer(rt, agent)
	if names := os.Getenv("ECHO_DEBUG_ENV"); names != "" {
		srv.Handle("GET /debug/env", debugEnv(strings.Split(names, ",")))
	}
	addr := ":8080"
	if p := os.Getenv("PORT"); p != "" {
		addr = ":" + p
	}
	if err := srv.ListenAndServe(context.Background(), addr); err != nil {
		log.Fatal(err)
	}
}

// debugEnv serves the process's arguments and the named environment variables, never the
// whole environment, which holds tool credentials.
func debugEnv(names []string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		env := map[string]string{}
		for _, n := range names {
			if v, ok := os.LookupEnv(strings.TrimSpace(n)); ok {
				env[strings.TrimSpace(n)] = v
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"args": os.Args, "env": env})
	}
}

// hostname is the pod name under Kubernetes; "unknown" when unreadable.
func hostname() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "unknown"
	}
	return h
}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
