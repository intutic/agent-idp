package main

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	adkconfig "github.com/kagent-dev/kagent/go/adk/pkg/config"
	"github.com/kagent-dev/kagent/go/api/bootstrap"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

// modelTarget is where the harness's model calls go, read from kagent's model config: the
// provider's base URL (the platform's LiteLLM, reached through Substrate's egress gateway), its
// extra headers, and whether the caller's bearer is the model key (kagent's api_key_passthrough,
// which ModelConfig.tokenPassthrough sets).
type modelTarget struct {
	Name        string
	Root        string // the base URL without a trailing /v1: the proxy forwards paths as they come
	Headers     map[string]string
	Passthrough bool
}

// readModel reads the model from kagent's AgentConfig, refusing a config whose tools no harness
// can call. Only the providers this platform renders for kagent are supported: OpenAI-compatible
// and Anthropic, each with a base URL.
func readModel(cfg *configv1.ADKConfig) (modelTarget, error) {
	agent := cfg.GetAgent()
	if len(agent.GetSseTools()) > 0 {
		// The contract's MCP is streamable HTTP; a RemoteMCPServer with protocol SSE is one no
		// harness can call, so the bridge refuses it rather than dropping the agent's tools.
		return modelTarget{}, fmt.Errorf("MCP server %s speaks SSE; the Agent Runtime Contract's harnesses call streamable HTTP servers only (RemoteMCPServer protocol STREAMABLE_HTTP)",
			agent.GetSseTools()[0].GetParams().GetUrl())
	}
	m := agent.GetModel()
	var baseURL string
	switch p := m.GetProvider().(type) {
	case *configv1.ADKModelConfig_Openai:
		baseURL = p.Openai.GetBaseUrl()
	case *configv1.ADKModelConfig_Anthropic:
		baseURL = p.Anthropic.GetBaseUrl()
	case nil:
		return modelTarget{}, fmt.Errorf("the agent config has no model")
	default:
		return modelTarget{}, fmt.Errorf("model provider %T is not supported by the bridge (openai, anthropic)", p)
	}
	if baseURL == "" {
		return modelTarget{}, fmt.Errorf("model %q has no base_url", m.GetModel())
	}
	if _, err := url.Parse(baseURL); err != nil {
		return modelTarget{}, fmt.Errorf("model base_url %q: %w", baseURL, err)
	}
	return modelTarget{
		Name:        m.GetModel(),
		Root:        strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/v1"),
		Headers:     m.GetHeaders(),
		Passthrough: m.GetApiKeyPassthrough(),
	}, nil
}

// kagentEnvRef is kagent's placeholder for a header value held in an environment variable.
var kagentEnvRef = regexp.MustCompile(`__KAGENT_ENV\[([A-Za-z0-9_]+)\]__`)

// expand resolves kagent's __KAGENT_ENV[NAME]__ placeholders from the bridge's environment.
func expand(v string, getenv func(string) string) string {
	return kagentEnvRef.ReplaceAllStringFunc(v, func(ref string) string {
		return getenv(kagentEnvRef.FindStringSubmatch(ref)[1])
	})
}

// toolName is a TOOL_<NAME> name for an MCP server: its host's first label, upper-cased with
// everything but letters and digits as "_" (the contract's rule for tool names).
var nonName = regexp.MustCompile(`[^A-Z0-9]+`)

func toolName(rawURL string) string {
	u, err := url.Parse(rawURL)
	host := rawURL
	if err == nil && u.Hostname() != "" {
		host = u.Hostname()
	}
	label, _, _ := strings.Cut(host, ".")
	name := strings.Trim(nonName.ReplaceAllString(strings.ToUpper(label), "_"), "_")
	if name == "" {
		name = "TOOL"
	}
	return name
}

// harnessEnv is the Agent Runtime Contract environment the harness child runs with: the
// bridge's own (the trust bundle, what the Harness set) less kagent's config variables, plus the
// model behind the bridge's proxy, the instruction, the workspace, and a TOOL_* set per MCP
// server kagent resolved for the agent.
func harnessEnv(cfg *configv1.ADKConfig, model modelTarget, proxyURL string, harnessPort int, environ []string,
	getenv func(string) string) []string {
	env := make([]string, 0, len(environ)+16)
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if name == bootstrap.Environment || name == "PORT" {
			continue
		}
		env = append(env, kv)
	}
	set := func(k, v string) { env = append(env, k+"="+v) }
	set("PORT", fmt.Sprint(harnessPort))
	set("AGENTIDP_MODEL_BASE_URL", proxyURL+"/v1")
	set("AGENTIDP_MODEL_NAME", model.Name)
	if instruction := cfg.GetAgent().GetInstruction(); instruction != "" {
		set("AGENTIDP_SYSTEM_MESSAGE", instruction)
	}
	if getenv("AGENTIDP_WORKSPACE") == "" {
		set("AGENTIDP_WORKSPACE", "/data") // kagent's durable dir, kept across snapshots
	}
	seen := map[string]int{}
	for _, t := range cfg.GetAgent().GetHttpTools() {
		toolURL := t.GetParams().GetUrl()
		name := toolName(toolURL)
		if seen[name]++; seen[name] > 1 {
			name = fmt.Sprintf("%s_%d", name, seen[name])
		}
		set("TOOL_"+name+"_URL", toolURL)
		set("TOOL_"+name+"_PROTOCOL", "mcp")
		// A Secret-backed header is __KAGENT_ENV[KAGENT_CREDENTIAL_…]__, whose variable holds
		// kagent's inert placeholder; Substrate's egress gateway writes the real value into the
		// header on the way out, so the harness only ever holds the placeholder.
		if auth := headerValue(t.GetParams().GetHeaders(), "Authorization"); auth != "" {
			set("TOOL_"+name+"_TOKEN", strings.TrimPrefix(expand(auth, getenv), "Bearer "))
		}
		if len(t.GetTools()) > 0 {
			tools := append([]string(nil), t.GetTools()...)
			sort.Strings(tools)
			set("TOOL_"+name+"_TOOLS", strings.Join(tools, ","))
		}
	}
	return env
}

func headerValue(h map[string]string, name string) string {
	for k, v := range h {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

// loadConfig fetches kagent's runtime bootstrap bundle the way kagent's byo example does (kagent
// 1.0.0 on: KAGENT_BOOTSTRAP_JSON names the bundle, and the runtime fetches it from the control
// plane) and returns its config.json, the protobuf JSON form of kagent.config.v1.ADKConfig, and
// its agent-card.json.
func loadConfig(ctx context.Context) (*configv1.ADKConfig, []byte, error) {
	if os.Getenv(bootstrap.Environment) == "" {
		return nil, nil, fmt.Errorf("%s is not set: the bridge runs inside a kagent byo Harness", bootstrap.Environment)
	}
	dir, err := os.MkdirTemp("", "kagent-config")
	if err != nil {
		return nil, nil, err
	}
	if err := adkconfig.MaterializeFromBootstrap(ctx, dir); err != nil {
		return nil, nil, fmt.Errorf("kagent bootstrap: %w", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return nil, nil, err
	}
	card, err := os.ReadFile(filepath.Join(dir, "agent-card.json"))
	if err != nil {
		return nil, nil, err
	}
	cfg, err := parseConfig(raw)
	return cfg, card, err
}

// parseConfig decodes an ADKConfig, ignoring fields this bridge does not know: kagent's alphas add
// fields, and the bridge reads only the model and tools.
func parseConfig(raw []byte) (*configv1.ADKConfig, error) {
	cfg := &configv1.ADKConfig{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("parsing kagent's config: %w", err)
	}
	return cfg, nil
}
