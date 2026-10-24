// Package arc is a Go SDK for writing a harness to the Agent Runtime Contract
// (docs/spec/agent-runtime-contract.md): a process that serves A2A for one agent, calls the
// agent's model at the address the platform gives it, and calls the tools the platform binds.
//
// A harness supplies an Agent (its card fields and a Reply function) and calls Serve. The SDK:
//
//   - reads the contract's environment (FromEnv): AGENTIDP_MODEL_BASE_URL, AGENTIDP_MODEL_NAME,
//     AGENTIDP_SYSTEM_MESSAGE, AGENTIDP_A2A_URL, AGENTIDP_WORKSPACE, and each bound tool's
//     TOOL_<NAME>_{URL,TOKEN,PROTOCOL,TOOLS};
//   - serves the agent card and A2A JSON-RPC on :8080, answering the v1.0 methods
//     (SendMessage, SendStreamingMessage, GetTask, CancelTask, SubscribeToTask) and the v0.3
//     ones (message/send, message/stream, tasks/get, tasks/cancel, tasks/resubscribe) on the
//     same endpoint, and the A2A v1.0 gRPC binding when ARC_GRPC_PORT is set;
//   - keeps each contextId's conversation, so Reply sees the turns before this one;
//   - calls the model with the x-agentidp-session header the platform sent the harness
//     (Chat), running the tool calls the model makes against the bound MCP servers and UTCP
//     manuals, each call presenting the binding's token as a bearer.
//
// ARC_INBOUND_TOKEN makes every A2A call (not the card) require that bearer, and
// ARC_TLS_CERT_FILE / ARC_TLS_KEY_FILE serve both listeners over TLS: for an agent that runs
// off the platform and is reached across a network the platform does not own.
package arc

import (
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// SessionHeader is the header a platform calls the harness with, naming the session the call
// belongs to; the harness sends it on to the model so usage is attributed to the session.
const SessionHeader = "X-AgentIDP-Session"

// Tool is one tool binding: an MCP server (Protocol "mcp") or a UTCP manual ("utcp"), its
// token, and the tools of it the agent may use (all when Allowed is empty).
type Tool struct {
	Name     string
	URL      string
	Token    string
	Protocol string
	Allowed  []string
}

// Runtime is the contract's environment, read once at start.
type Runtime struct {
	ModelBaseURL  string
	ModelName     string
	SystemMessage string
	// A2AURL is the address clients reach the agent at, which the card advertises.
	A2AURL    string
	Workspace string
	Tools     []Tool

	// GRPCPort, when set, serves the A2A v1.0 gRPC binding on that port; GRPCURL is the
	// address the card advertises for it (default: A2AURL's host on GRPCPort).
	GRPCPort string
	GRPCURL  string
	// InboundToken, when set, is the bearer every A2A call must present.
	InboundToken string
	// TLSCertFile and TLSKeyFile, when both set, serve TLS.
	TLSCertFile string
	TLSKeyFile  string
	// TurnTimeout, when positive (AGENTIDP_TURN_TIMEOUT_SECONDS), fails a turn that runs
	// longer; zero leaves a turn bounded only by the sandbox's own lifetime.
	TurnTimeout time.Duration

	toolCache toolCache
}

var toolEnv = regexp.MustCompile(`^TOOL_([A-Z0-9_]+)_(URL|TOKEN|PROTOCOL|TOOLS)$`)

// FromEnv reads the Runtime from the process environment. defaultSystemMessage applies when
// AGENTIDP_SYSTEM_MESSAGE is unset.
func FromEnv(defaultSystemMessage string) *Runtime {
	rt := &Runtime{
		ModelBaseURL:  strings.TrimRight(os.Getenv("AGENTIDP_MODEL_BASE_URL"), "/"),
		ModelName:     os.Getenv("AGENTIDP_MODEL_NAME"),
		SystemMessage: os.Getenv("AGENTIDP_SYSTEM_MESSAGE"),
		A2AURL:        os.Getenv("AGENTIDP_A2A_URL"),
		Workspace:     os.Getenv("AGENTIDP_WORKSPACE"),
		GRPCPort:      os.Getenv("ARC_GRPC_PORT"),
		GRPCURL:       os.Getenv("ARC_GRPC_URL"),
		InboundToken:  os.Getenv("ARC_INBOUND_TOKEN"),
		TLSCertFile:   os.Getenv("ARC_TLS_CERT_FILE"),
		TLSKeyFile:    os.Getenv("ARC_TLS_KEY_FILE"),
	}
	if rt.SystemMessage == "" {
		rt.SystemMessage = defaultSystemMessage
	}
	if secs, err := strconv.ParseFloat(os.Getenv("AGENTIDP_TURN_TIMEOUT_SECONDS"), 64); err == nil && secs > 0 {
		rt.TurnTimeout = time.Duration(secs * float64(time.Second))
	}
	rt.Tools = toolsFromEnv(os.Environ())
	return rt
}

func toolsFromEnv(environ []string) []Tool {
	byName := map[string]*Tool{}
	for _, kv := range environ {
		key, value, _ := strings.Cut(kv, "=")
		m := toolEnv.FindStringSubmatch(key)
		if m == nil {
			continue
		}
		name := strings.ToLower(m[1])
		t := byName[name]
		if t == nil {
			t = &Tool{Name: name, Protocol: "mcp"}
			byName[name] = t
		}
		switch m[2] {
		case "URL":
			t.URL = value
		case "TOKEN":
			t.Token = value
		case "PROTOCOL":
			t.Protocol = strings.ToLower(value)
		case "TOOLS":
			for _, n := range strings.Split(value, ",") {
				if n = strings.TrimSpace(n); n != "" {
					t.Allowed = append(t.Allowed, n)
				}
			}
		}
	}
	tools := make([]Tool, 0, len(byName))
	for _, t := range byName {
		tools = append(tools, *t)
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	return tools
}

// APIKey is the model API key a client library wants. The platform never hands a harness a
// credential (the proxy in front of the model holds it), so this is a placeholder unless
// AGENTIDP_MODEL_API_KEY is set.
func (rt *Runtime) APIKey() string {
	if k := os.Getenv("AGENTIDP_MODEL_API_KEY"); k != "" {
		return k
	}
	return "harness-has-no-credential"
}
