// puter-model-adapter lets Puter's Ollama provider (its only AI provider with a configurable base
// URL) call the platform's model router. To Puter it is an Ollama: GET /api/tags lists the one
// model the platform's key may call. Its chat completions (POST /v1/chat/completions, the one call
// Puter makes; nothing else under /v1) are forwarded to the gateway's router with that key, their
// model set to that model, the answer (streamed or not) passed back as it comes. Puter sends the fixed key "ollama", so the adapter must be reachable
// from Puter only (hack/puter's NetworkPolicy).
//
//	GATEWAY_URL     the router's OpenAI base URL on the gateway (status.modelAccess.baseURL)
//	MODEL           the model the key may call (status.modelAccess.model)
//	API_KEY_FILE    the file holding the key (the api-key of status.modelAccess.apiKeySecret)
//	LISTEN          the address to listen on (default :11434, Ollama's)
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

type adapter struct {
	gateway, model, keyFile string
	client                  *http.Client
}

func main() {
	a := &adapter{gateway: strings.TrimSuffix(os.Getenv("GATEWAY_URL"), "/"), model: os.Getenv("MODEL"),
		keyFile: os.Getenv("API_KEY_FILE"), client: &http.Client{}}
	if a.gateway == "" || a.model == "" || a.keyFile == "" {
		log.Fatal("puter-model-adapter: GATEWAY_URL, MODEL and API_KEY_FILE must be set")
	}
	addr := os.Getenv("LISTEN")
	if addr == "" {
		addr = ":11434"
	}
	srv := &http.Server{Addr: addr, Handler: a.handler(), ReadHeaderTimeout: 10 * time.Second}
	log.Printf("puter-model-adapter: %s -> %s as %s", addr, a.gateway, a.model)
	log.Fatal(srv.ListenAndServe())
}

func (a *adapter) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	// Ollama's model list, which Puter reads models[].name from.
	mux.HandleFunc("GET /api/tags", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"models": []any{map[string]any{
			"name": a.model, "model": a.model, "modified_at": "1970-01-01T00:00:00Z", "size": 0, "details": map[string]any{}}}})
	})
	// The one call Puter's Ollama provider makes (OpenAI's chat.completions). Nothing else under
	// /v1 goes out on Puter's key: not files, batches, fine-tuning or the router's other APIs.
	mux.HandleFunc("POST /v1/chat/completions", a.forward)
	return mux
}

// forward sends an OpenAI-compatible call to the gateway with the key, its model replaced.
func (a *adapter) forward(w http.ResponseWriter, r *http.Request) {
	key, err := os.ReadFile(a.keyFile) // read per call: the key Secret is mounted, and rotates
	if err != nil {
		http.Error(w, "reading the model key: "+err.Error(), http.StatusInternalServerError)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if body, err = withModel(body, a.model); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	up, err := http.NewRequestWithContext(r.Context(), r.Method, a.gateway+strings.TrimPrefix(r.URL.Path, "/v1")+query(r), bytes.NewReader(body))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	up.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(key)))
	if ct := r.Header.Get("Content-Type"); ct != "" {
		up.Header.Set("Content-Type", ct)
	}
	if ac := r.Header.Get("Accept"); ac != "" {
		up.Header.Set("Accept", ac)
	}
	resp, err := a.client.Do(up)
	if err != nil {
		http.Error(w, "calling the model router: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	for _, h := range []string{"Content-Type", "Cache-Control"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	flushCopy(w, resp.Body)
}

func query(r *http.Request) string {
	if r.URL.RawQuery == "" {
		return ""
	}
	return "?" + r.URL.RawQuery
}

// withModel sets a JSON body's "model" to model; an empty body stays empty (a GET).
func withModel(body []byte, model string) ([]byte, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return body, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("the request body is not a JSON object: %w", err)
	}
	raw, _ := json.Marshal(model)
	m["model"] = raw
	return json.Marshal(m)
}

// flushCopy copies src to w, flushing after every read so a stream reaches Puter as it comes.
func flushCopy(w http.ResponseWriter, src io.Reader) {
	f, _ := w.(http.Flusher)
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if f != nil {
				f.Flush()
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				log.Printf("puter-model-adapter: reading the router's answer: %v", err)
			}
			return
		}
	}
}
