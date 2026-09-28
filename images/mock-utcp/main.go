// mock-utcp is the kind/CI stand-in for a UTCP tool provider: it publishes a manual at
// GET /utcp describing one http tool, "echo", and serves that tool at POST /echo behind the
// bearer token MOCK_UTCP_TOKEN (any value when unset). No MCP anywhere: a harness reads the
// manual and calls the tool the way the manual says, which is the point of the protocol.
package main

import (
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"os"
)

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	baseURL := flag.String("base-url", envOr("MOCK_UTCP_BASE_URL", "http://mock-utcp:8080"), "the URL tools are advertised at in the manual")
	flag.Parse()
	token := os.Getenv("MOCK_UTCP_TOKEN")

	authed := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if token != "" && r.Header.Get("Authorization") != "Bearer "+token {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			next(w, r)
		}
	}

	manual := map[string]any{
		"utcp_version":   "1.0",
		"manual_version": "1.0.0",
		"tools": []map[string]any{{
			"name":        "echo",
			"description": "Echoes the given text back with a fixed, deterministic prefix.",
			"tags":        []string{"test"},
			"inputs": map[string]any{
				"type":       "object",
				"properties": map[string]any{"text": map[string]any{"type": "string"}},
				"required":   []string{"text"},
			},
			"outputs": map[string]any{
				"type":       "object",
				"properties": map[string]any{"text": map[string]any{"type": "string"}},
			},
			"tool_call_template": map[string]any{
				"call_template_type": "http",
				"url":                *baseURL + "/echo",
				"http_method":        "POST",
				"content_type":       "application/json",
				"auth": map[string]any{
					"auth_type": "api_key",
					"api_key":   "Bearer ${TOKEN}",
					"var_name":  "Authorization",
					"location":  "header",
				},
			},
		}},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	// The manual itself is public, as most providers' are; the tools are not.
	mux.HandleFunc("GET /utcp", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(manual)
	})
	mux.HandleFunc("POST /echo", authed(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "mock-utcp-echo: " + in.Text})
	}))

	log.Printf("mock-utcp listening on %s (manual at /utcp, tool echo at /echo, token check %v)", *addr, token != "")
	log.Fatal(http.ListenAndServe(*addr, mux))
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}
