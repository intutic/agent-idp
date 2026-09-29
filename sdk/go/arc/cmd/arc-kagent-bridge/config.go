package main

import (
	"fmt"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"

	adkapi "github.com/kagent-dev/kagent/go/api/adk"
)

// modelTarget is where the harness's model calls go, read from kagent's model config: the
// provider's base URL (the platform's LiteLLM, reached through kagent's egress gateway), its
// extra headers, and whether the caller's bearer is the model key (apiKeyPassthrough).
type modelTarget struct {
	Name        string
	Root        string // the base URL without a trailing /v1: the proxy forwards paths as they come
	Headers     map[string]string
	Passthrough bool
}

// readModel reads the model from kagent's AgentConfig, refusing a config whose tools no harness
// can call. Only the providers this platform renders for kagent are supported: OpenAI-compatible
// and Anthropic, each with a base URL.
func readModel(cfg *adkapi.AgentConfig) (modelTarget, error) {
	if len(cfg.SseTools) > 0 {
		// The contract's MCP is streamable HTTP; a RemoteMCPServer with protocol SSE is one no
		// harness can call, so the bridge refuses it rather than dropping the agent's tools.
		return modelTarget{}, fmt.Errorf("MCP server %s speaks SSE; the Agent Runtime Contract's harnesses call streamable HTTP servers only (RemoteMCPServer protocol STREAMABLE_HTTP)",
			cfg.SseTools[0].Params.Url)
	}
	var base adkapi.BaseModel
	var baseURL string
	switch m := cfg.Model.(type) {
	case *adkapi.OpenAI:
		base, baseURL = m.BaseModel, m.BaseUrl
	case *adkapi.Anthropic:
		base, baseURL = m.BaseModel, m.BaseUrl
	case nil:
		return modelTarget{}, fmt.Errorf("the agent config has no model")
	default:
		return modelTarget{}, fmt.Errorf("model type %q is not supported by the bridge (openai, anthropic)", cfg.Model.GetType())
	}
	if baseURL == "" {
		return modelTarget{}, fmt.Errorf("model %q has no base_url", base.Model)
	}
	if _, err := url.Parse(baseURL); err != nil {
		return modelTarget{}, fmt.Errorf("model base_url %q: %w", baseURL, err)
	}
	return modelTarget{
		Name:        base.Model,
		Root:        strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/v1"),
		Headers:     base.Headers,
		Passthrough: base.APIKeyPassthrough,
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
func harnessEnv(cfg *adkapi.AgentConfig, model modelTarget, proxyURL string, harnessPort int, environ []string,
	getenv func(string) string) []string {
	env := make([]string, 0, len(environ)+16)
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if name == "KAGENT_CONFIG_JSON" || name == "KAGENT_AGENT_CARD_JSON" || name == "PORT" {
			continue
		}
		env = append(env, kv)
	}
	set := func(k, v string) { env = append(env, k+"="+v) }
	set("PORT", fmt.Sprint(harnessPort))
	set("AGENTIDP_MODEL_BASE_URL", proxyURL+"/v1")
	set("AGENTIDP_MODEL_NAME", model.Name)
	if cfg.Instruction != "" {
		set("AGENTIDP_SYSTEM_MESSAGE", cfg.Instruction)
	}
	if getenv("AGENTIDP_WORKSPACE") == "" {
		set("AGENTIDP_WORKSPACE", "/data") // kagent's durable dir, kept across snapshots
	}
	seen := map[string]int{}
	for _, t := range cfg.HttpTools {
		name := toolName(t.Params.Url)
		if seen[name]++; seen[name] > 1 {
			name = fmt.Sprintf("%s_%d", name, seen[name])
		}
		set("TOOL_"+name+"_URL", t.Params.Url)
		set("TOOL_"+name+"_PROTOCOL", "mcp")
		if auth := headerValue(t.Params.Headers, "Authorization"); auth != "" {
			set("TOOL_"+name+"_TOKEN", strings.TrimPrefix(expand(auth, getenv), "Bearer "))
		}
		if len(t.Tools) > 0 {
			tools := append([]string(nil), t.Tools...)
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

// loadConfig parses kagent's KAGENT_CONFIG_JSON.
func loadConfig() (*adkapi.AgentConfig, error) {
	raw := os.Getenv("KAGENT_CONFIG_JSON")
	if raw == "" {
		return nil, fmt.Errorf("KAGENT_CONFIG_JSON is not set: the bridge runs inside a kagent byo Harness")
	}
	cfg := &adkapi.AgentConfig{}
	if err := cfg.UnmarshalJSON([]byte(raw)); err != nil {
		return nil, fmt.Errorf("parsing KAGENT_CONFIG_JSON: %w", err)
	}
	return cfg, nil
}
