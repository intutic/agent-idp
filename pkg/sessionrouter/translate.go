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

package sessionrouter

import (
	"context"
	"iter"
	"log"
	"net/http"
	"slices"
	"strings"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2acompat/a2av0"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// A2A version translation. Every agent is offered to clients in A2A 1.0 and 0.3; an upstream
// that answers only one — kagent 0.10's own A2A server (0.3), or a harness whose HarnessClass
// declares a2aVersions — gets the other translated here. The router serves the client's version
// with a2a-go's JSON-RPC handler for it, over a RequestHandler that forwards each call to the
// upstream through a2a-go's client transport for the version the upstream speaks; a2a-go maps
// the messages, tasks and stream events between the two. A request in a version the upstream
// answers is proxied untouched.

// A2A JSON-RPC versions, as Target.Versions lists them.
const (
	A2AVersion10 = "1.0"
	A2AVersion03 = "0.3"
)

// requestVersion is the A2A version a JSON-RPC method belongs to: every v0.3 method has a "/".
func requestVersion(method string) string {
	if strings.Contains(method, "/") {
		return A2AVersion03
	}
	return A2AVersion10
}

// needsTranslation reports whether a request's method is in a version the upstream does not
// answer. No versions means an upstream that answers both. A body that is not JSON-RPC (a card
// GET) is never translated.
func needsTranslation(method string, versions []string) bool {
	return method != "" && len(versions) > 0 && !slices.Contains(versions, requestVersion(method))
}

// translate answers req, a call in the other version than the upstream at upstreamURL speaks.
func (r *Router) translate(w http.ResponseWriter, req *http.Request, method, upstreamURL string, versions []string) {
	hc := &http.Client{Transport: r.Transport} // no timeout: a stream lasts as long as the turn
	var upstream a2aclient.Transport
	target := A2AVersion03
	if slices.Contains(versions, A2AVersion10) {
		upstream, target = a2aclient.NewJSONRPCTransport(upstreamURL, hc), A2AVersion10
	} else {
		upstream = a2av0.NewJSONRPCTransport(a2av0.JSONRPCTransportConfig{URL: upstreamURL, Client: hc})
	}
	fwd := &forwarder{upstream: upstream}
	var h http.Handler
	if requestVersion(method) == A2AVersion10 {
		h = a2asrv.NewJSONRPCHandler(fwd)
	} else {
		h = a2av0.NewJSONRPCHandler(fwd)
	}
	log.Printf("sessionrouter: translating A2A %s %s to %s for %s", requestVersion(method), method, target, upstreamURL)
	h.ServeHTTP(w, req)
}

// forwarder is an a2asrv.RequestHandler that makes each call on an upstream agent, carrying the
// inbound call's headers (the session, the agent, the caller's credentials) along.
type forwarder struct {
	upstream a2aclient.Transport
}

var _ a2asrv.RequestHandler = (*forwarder)(nil)

// hopHeaders are request headers that describe this hop, not the call; the upstream transport
// sets its own.
var hopHeaders = map[string]bool{
	"accept": true, "accept-encoding": true, "connection": true, "content-length": true, "content-type": true,
	"host": true, "keep-alive": true, "proxy-authorization": true, "te": true, "trailer": true,
	"transfer-encoding": true, "upgrade": true,
}

func params(ctx context.Context) a2aclient.ServiceParams {
	out := a2aclient.ServiceParams{}
	cc, ok := a2asrv.CallContextFrom(ctx)
	if !ok {
		return out
	}
	for k, v := range cc.ServiceParams().List() {
		if !hopHeaders[strings.ToLower(k)] {
			out[k] = v
		}
	}
	return out
}

func (f *forwarder) GetTask(ctx context.Context, req *a2a.GetTaskRequest) (*a2a.Task, error) {
	return f.upstream.GetTask(ctx, params(ctx), req)
}

func (f *forwarder) ListTasks(ctx context.Context, req *a2a.ListTasksRequest) (*a2a.ListTasksResponse, error) {
	return f.upstream.ListTasks(ctx, params(ctx), req)
}

func (f *forwarder) CancelTask(ctx context.Context, req *a2a.CancelTaskRequest) (*a2a.Task, error) {
	return f.upstream.CancelTask(ctx, params(ctx), req)
}

func (f *forwarder) SendMessage(ctx context.Context, req *a2a.SendMessageRequest) (a2a.SendMessageResult, error) {
	return f.upstream.SendMessage(ctx, params(ctx), req)
}

func (f *forwarder) SubscribeToTask(ctx context.Context, req *a2a.SubscribeToTaskRequest) iter.Seq2[a2a.Event, error] {
	return f.upstream.SubscribeToTask(ctx, params(ctx), req)
}

func (f *forwarder) SendStreamingMessage(ctx context.Context, req *a2a.SendMessageRequest) iter.Seq2[a2a.Event, error] {
	return f.upstream.SendStreamingMessage(ctx, params(ctx), req)
}

func (f *forwarder) GetTaskPushConfig(ctx context.Context, req *a2a.GetTaskPushConfigRequest) (*a2a.PushConfig, error) {
	return f.upstream.GetTaskPushConfig(ctx, params(ctx), req)
}

func (f *forwarder) ListTaskPushConfigs(ctx context.Context, req *a2a.ListTaskPushConfigRequest) (*a2a.ListTaskPushConfigResponse, error) {
	configs, err := f.upstream.ListTaskPushConfigs(ctx, params(ctx), req)
	if err != nil {
		return nil, err
	}
	return &a2a.ListTaskPushConfigResponse{Configs: configs}, nil
}

func (f *forwarder) CreateTaskPushConfig(ctx context.Context, req *a2a.PushConfig) (*a2a.PushConfig, error) {
	return f.upstream.CreateTaskPushConfig(ctx, params(ctx), req)
}

func (f *forwarder) DeleteTaskPushConfig(ctx context.Context, req *a2a.DeleteTaskPushConfigRequest) error {
	return f.upstream.DeleteTaskPushConfig(ctx, params(ctx), req)
}

func (f *forwarder) GetExtendedAgentCard(ctx context.Context, req *a2a.GetExtendedAgentCardRequest) (*a2a.AgentCard, error) {
	return f.upstream.GetExtendedAgentCard(ctx, params(ctx), req)
}
