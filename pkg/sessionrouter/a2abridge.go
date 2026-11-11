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
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	a2apb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
)

// The kagent 1.0 A2A bridge. A kagent 1.0 agent has no HTTP endpoint: its Session is reached over
// A2A v1.0 **gRPC** on the kagent controller's gateway, addressed by the request's tenant (the
// Agent, "namespace/name") and the message's contextId (the Session's id), and scoped to the
// principal that created it. Clients reach
// it through the gateway with A2A JSON-RPC over HTTP, in v1.0 or v0.3. The bridge carries both:
// a send (message/send, SendMessage) is aggregated into one response, a streaming send
// (message/stream, SendStreamingMessage) is relayed as server-sent events, and the task calls
// (tasks/get, tasks/cancel, tasks/resubscribe; GetTask, CancelTask, SubscribeToTask) go to the
// instance as they are. v1.0 JSON-RPC is the protobuf JSON form of the gRPC messages, so it
// crosses as protojson; v0.3 is translated. Anything else is JSON-RPC "method not found".

// PrincipalHeader is the metadata key kagent's gateway reads the caller from (insecure auth mode).
const PrincipalHeader = "x-user-id"

// A2ABridge holds the kagent controller connection the router uses for gRPC targets.
type A2ABridge struct {
	// Endpoint is the kagent controller's gRPC address (host:port or grpc:// URL).
	Endpoint string
	// Principal is the x-user-id the instances were created under (must match the broker's).
	Principal string

	mu     sync.Mutex
	conn   *grpc.ClientConn
	client a2apb.A2AServiceClient
}

func (b *A2ABridge) dial() (a2apb.A2AServiceClient, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.client != nil {
		return b.client, nil
	}
	target := strings.TrimPrefix(strings.TrimPrefix(b.Endpoint, "grpc://"), "dns:///")
	conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, err
	}
	b.conn, b.client = conn, a2apb.NewA2AServiceClient(conn)
	return b.client, nil
}

// jsonrpcRequest is a JSON-RPC 2.0 request; Params is decoded per method and version.
type jsonrpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// v03SendParams is a v0.3 send's params: the message, with kind-tagged parts.
type v03SendParams struct {
	Message struct {
		MessageID string `json:"messageId"`
		ContextID string `json:"contextId"`
		TaskID    string `json:"taskId"`
		Parts     []struct {
			Kind string          `json:"kind"`
			Text string          `json:"text"`
			Data json.RawMessage `json:"data"`
		} `json:"parts"`
	} `json:"message"`
}

var protoIn = protojson.UnmarshalOptions{DiscardUnknown: true}

// isV1 reports whether a method is A2A v1.0's (v0.3 method names all have a "/").
func isV1(method string) bool { return !strings.Contains(method, "/") }

// sendMessage decodes a send's message for the Session, and returns the contextId the client
// sent. The client's contextId never goes on the wire: the caller puts the kagent Session's id
// there (a send with no contextId would make kagent's gateway create a new Session), and the
// client's id is restored on the reply.
func sendMessage(rpc jsonrpcRequest) (*a2apb.Message, string, error) {
	var msg *a2apb.Message
	if isV1(rpc.Method) {
		var req a2apb.SendMessageRequest
		if len(rpc.Params) > 0 {
			if err := protoIn.Unmarshal(rpc.Params, &req); err != nil {
				return nil, "", err
			}
		}
		msg = req.GetMessage()
		if msg == nil {
			msg = &a2apb.Message{}
		}
	} else {
		var params v03SendParams
		if len(rpc.Params) > 0 {
			if err := json.Unmarshal(rpc.Params, &params); err != nil {
				return nil, "", err
			}
		}
		msg = &a2apb.Message{MessageId: params.Message.MessageID, ContextId: params.Message.ContextID, TaskId: params.Message.TaskID}
		for _, p := range params.Message.Parts {
			switch p.Kind {
			case "text":
				msg.Parts = append(msg.Parts, &a2apb.Part{Content: &a2apb.Part_Text{Text: p.Text}})
			case "data":
				var v any
				if err := json.Unmarshal(p.Data, &v); err == nil {
					if sv, err := structpb.NewValue(v); err == nil {
						msg.Parts = append(msg.Parts, &a2apb.Part{Content: &a2apb.Part_Data{Data: sv}})
					}
				}
			}
		}
	}
	clientContext := msg.GetContextId()
	msg.ContextId, msg.Role = "", a2apb.Role_ROLE_USER
	if msg.MessageId == "" {
		msg.MessageId = fmt.Sprintf("m-%d", time.Now().UnixNano())
	}
	return msg, clientContext, nil
}

// serveGRPC handles one HTTP JSON-RPC request against the session's kagent Session.
func (r *Router) serveGRPC(w http.ResponseWriter, req *http.Request, target Target) {
	if r.Bridge == nil {
		WriteJSONRPCError(w, http.StatusBadGateway, -32000, "session router: kagent v1 target but no A2A bridge configured (KAGENT_GRPC_ENDPOINT)")
		return
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		WriteJSONRPCError(w, http.StatusBadRequest, -32700, "session router: reading request body: "+err.Error())
		return
	}
	var rpc jsonrpcRequest
	if err := json.Unmarshal(body, &rpc); err != nil {
		WriteJSONRPCError(w, http.StatusBadRequest, -32700, "session router: parse error: "+err.Error())
		return
	}
	if !sendMethods[rpc.Method] && !taskMethods[rpc.Method] {
		writeJSONRPCErrorID(w, http.StatusOK, rpc.ID, -32601, "method not found: "+rpc.Method+" (the kagent v1 bridge carries sends and task calls)")
		return
	}

	client, err := r.Bridge.dial()
	if err != nil {
		WriteJSONRPCError(w, http.StatusBadGateway, -32000, "session router: dialing kagent controller: "+err.Error())
		return
	}
	principal := r.Bridge.Principal
	if principal == "" {
		principal = "agentidp-operator"
	}
	ctx, cancel := context.WithTimeout(req.Context(), r.readyTimeout()*3)
	defer cancel()
	// The bridge speaks A2A v1.0's gRPC methods. kagent 1.0.0's A2A server (a2a-go 2.7) reads a
	// call without A2A-Version as 0.3 and refuses it as VersionNotSupported.
	ctx = metadata.AppendToOutgoingContext(ctx, PrincipalHeader, principal, a2a.SvcParamVersion, string(a2a.Version))
	// The session's own model credential travels with the call as the bearer: kagent's ADK
	// forwards it as the model API key (ModelConfig.tokenPassthrough), so LiteLLM attributes
	// the call to the session (Part 1 S4). A caller's own credential is the gateway's and never
	// travels on (the gateway and its ext-proc hook remove it before this router).
	if target.BearerToken != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+target.BearerToken)
	}
	call := bridgeCall{w: w, rpc: rpc, target: target, principal: principal}
	if taskMethods[rpc.Method] {
		r.bridgeTask(ctx, client, call)
		return
	}
	r.bridgeSend(ctx, client, call)
}

// bridgeCall is one JSON-RPC call on its way to a kagent Session.
type bridgeCall struct {
	w         http.ResponseWriter
	rpc       jsonrpcRequest
	target    Target
	principal string
	contextID string // the conversation's contextId, restored on every reply
}

// tenant is the kagent Agent the call is addressed to, in A2A's "namespace/name" tenant form.
func (c bridgeCall) tenant() string { return c.target.Namespace + "/" + c.target.Agent }

func (c bridgeCall) conversation(clientContext string) string {
	if c.target.ContextID != "" {
		return c.target.ContextID
	}
	return clientContext
}

func (r *Router) bridgeSend(ctx context.Context, client a2apb.A2AServiceClient, call bridgeCall) {
	msg, clientContext, err := sendMessage(call.rpc)
	if err != nil {
		writeJSONRPCErrorID(call.w, http.StatusOK, call.rpc.ID, -32602, "invalid params: "+err.Error())
		return
	}
	call.contextID = call.conversation(clientContext)
	msg.ContextId = call.target.InstanceID
	// SendStreamingMessage, not SendMessage: kagent's ADK runtime emits the agent's reply as
	// TaskArtifactUpdate events, and the unary call returns the bare Task before the store has
	// the artifacts (found live, 2026-09-23: "completed", history = the user's message only).
	// The stream carries every event of the turn, so aggregate it into one Task and answer.
	//
	// The first event is read before any header goes out, so "instance not ready" and the other
	// gRPC failures below stay ordinary JSON-RPC errors with real status codes; once the stream
	// is open the client only ever sees events.
	stream, first, err := sendAccepted(ctx, client, &a2apb.SendMessageRequest{Tenant: call.tenant(), Message: msg}, time.Now().Add(r.readyTimeout()))
	if err == nil && first != nil && (call.rpc.Method == "message/stream" || call.rpc.Method == "SendStreamingMessage") {
		if streamErr := call.relay(stream, first); streamErr != nil {
			log.Printf("sessionrouter: %s for session %s ended with %v", call.rpc.Method, call.target.InstanceID, streamErr)
		}
		return
	}
	var task *a2apb.Task
	var message *a2apb.Message
	if err == nil && first != nil {
		task, message, err = aggregateStream(&replayFirst{stream, first})
	}
	if err != nil {
		call.sendFailed(err)
		return
	}
	if task == nil && message == nil {
		WriteJSONRPCError(call.w, http.StatusBadGateway, -32000, "session router: kagent returned an empty A2A stream")
		return
	}
	call.answer(task, message)
}

// sendFailed answers a send kagent refused, before any event reached the client.
func (c bridgeCall) sendFailed(err error) {
	switch status.Code(err) {
	case codes.NotFound, codes.FailedPrecondition, codes.Unavailable:
		c.w.Header().Set("Retry-After", "5")
		WriteJSONRPCError(c.w, http.StatusServiceUnavailable, -32000,
			"session router: kagent session "+c.target.InstanceID+" not ready: "+status.Convert(err).Message())
	case codes.PermissionDenied, codes.Unauthenticated:
		WriteJSONRPCError(c.w, http.StatusBadGateway, -32000,
			fmt.Sprintf("session router: kagent refused principal %q for session %s: %s", c.principal, c.target.InstanceID, status.Convert(err).Message()))
	default:
		WriteJSONRPCError(c.w, http.StatusBadGateway, -32000, "session router: kagent "+c.rpc.Method+": "+err.Error())
	}
}

// taskParams are a task call's params in either version: the task id and, for a get, how much
// history to return.
type taskParams struct {
	ID            string `json:"id"`
	HistoryLength *int32 `json:"historyLength"`
}

func (r *Router) bridgeTask(ctx context.Context, client a2apb.A2AServiceClient, call bridgeCall) {
	var params taskParams
	if len(call.rpc.Params) > 0 {
		_ = json.Unmarshal(call.rpc.Params, &params)
	}
	if params.ID == "" {
		writeJSONRPCErrorID(call.w, http.StatusOK, call.rpc.ID, -32602, "invalid params: a task call needs params.id")
		return
	}
	call.contextID = call.target.ContextID
	var task *a2apb.Task
	var err error
	switch call.rpc.Method {
	case "tasks/get", "GetTask":
		task, err = client.GetTask(ctx, &a2apb.GetTaskRequest{Tenant: call.tenant(), Id: params.ID, HistoryLength: params.HistoryLength})
	case "tasks/cancel", "CancelTask":
		task, err = client.CancelTask(ctx, &a2apb.CancelTaskRequest{Tenant: call.tenant(), Id: params.ID})
	default: // tasks/resubscribe, SubscribeToTask
		var stream grpc.ServerStreamingClient[a2apb.StreamResponse]
		var first *a2apb.StreamResponse
		if stream, err = client.SubscribeToTask(ctx, &a2apb.SubscribeToTaskRequest{Tenant: call.tenant(), Id: params.ID}); err == nil {
			first, err = stream.Recv()
		}
		if err == nil {
			if streamErr := call.relay(stream, first); streamErr != nil {
				log.Printf("sessionrouter: %s for session %s ended with %v", call.rpc.Method, call.target.InstanceID, streamErr)
			}
			return
		}
		if err == io.EOF {
			writeJSONRPCErrorID(call.w, http.StatusOK, call.rpc.ID, -32000, "session router: kagent ended the task subscription without an event")
			return
		}
	}
	if err != nil {
		switch status.Code(err) {
		case codes.NotFound:
			writeJSONRPCErrorID(call.w, http.StatusOK, call.rpc.ID, taskNotFound, "task not found: "+status.Convert(err).Message())
		case codes.FailedPrecondition:
			writeJSONRPCErrorID(call.w, http.StatusOK, call.rpc.ID, -32002, "task not cancelable: "+status.Convert(err).Message())
		default:
			call.sendFailed(err)
		}
		return
	}
	call.answer(task, nil)
}

// answer writes one JSON-RPC result — a task, else a message — in the request's version, with
// the conversation's contextId.
func (c bridgeCall) answer(task *a2apb.Task, message *a2apb.Message) {
	var result any
	switch {
	case isV1(c.rpc.Method) && c.rpc.Method != "SendMessage":
		result = c.v1(&a2apb.StreamResponse{Payload: &a2apb.StreamResponse_Task{Task: task}})["task"] // GetTask, CancelTask: the bare Task
	case isV1(c.rpc.Method) && task != nil:
		result = c.v1(&a2apb.StreamResponse{Payload: &a2apb.StreamResponse_Task{Task: task}})
	case isV1(c.rpc.Method):
		result = c.v1(&a2apb.StreamResponse{Payload: &a2apb.StreamResponse_Message{Message: message}})
	case task != nil:
		v := taskToV03(task)
		if c.contextID != "" {
			v["contextId"] = c.contextID
		}
		result = v
	default:
		v := messageToV03(message)
		if c.contextID != "" {
			v["contextId"] = c.contextID
		}
		result = v
	}
	c.w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(c.w).Encode(map[string]any{"jsonrpc": "2.0", "id": c.rpc.ID, "result": result})
}

// v1 renders an A2A v1.0 event as its JSON-RPC form (the protobuf JSON of a StreamResponse:
// {"task"|"message"|"statusUpdate"|"artifactUpdate": ...}) with the conversation's contextId.
func (c bridgeCall) v1(ev *a2apb.StreamResponse) map[string]any {
	if c.contextID != "" {
		switch p := ev.GetPayload().(type) {
		case *a2apb.StreamResponse_Task:
			p.Task.ContextId = c.contextID
		case *a2apb.StreamResponse_Message:
			p.Message.ContextId = c.contextID
		case *a2apb.StreamResponse_StatusUpdate:
			p.StatusUpdate.ContextId = c.contextID
		case *a2apb.StreamResponse_ArtifactUpdate:
			p.ArtifactUpdate.ContextId = c.contextID
		}
	}
	raw, err := protojson.Marshal(ev)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

// relay streams an instance's events to the client as server-sent events in the request's
// version.
func (c bridgeCall) relay(stream grpc.ServerStreamingClient[a2apb.StreamResponse], first *a2apb.StreamResponse) error {
	if isV1(c.rpc.Method) {
		return writeSSEStreamV1(c.w, stream, first, c)
	}
	return writeSSEStream(c.w, stream, first, c.rpc.ID, c.contextID)
}

// sendAccepted opens the stream and reads its first event, sending again while kagent reports
// the input as not accepted. Since 1.0.0-alpha4 kagent reserves a dispatch per instance and,
// when the instance's runtime cannot take the input yet, revokes it and answers
// KAGENT_SEND_NOT_ACCEPTED with a retry hint: the input never reached the agent, so sending the
// same message again is safe. Retries stop at until; no other failure is retried. Found in a
// full e2e-fast run: a burst of 30 new conversations on one Substrate worker had 24 refused
// after 5 s each, and M24's detector saw six calls instead of thirty.
func sendAccepted(
	ctx context.Context, client a2apb.A2AServiceClient, req *a2apb.SendMessageRequest, until time.Time,
) (grpc.ServerStreamingClient[a2apb.StreamResponse], *a2apb.StreamResponse, error) {
	for {
		stream, err := client.SendStreamingMessage(ctx, req)
		var first *a2apb.StreamResponse
		if err == nil {
			if first, err = stream.Recv(); err == io.EOF {
				return stream, nil, nil
			}
		}
		wait, retry := notAccepted(err)
		if !retry || time.Now().Add(wait).After(until) {
			return stream, first, err
		}
		select {
		case <-ctx.Done():
			return stream, nil, err
		case <-time.After(wait):
		}
	}
}

// notAccepted reports whether err is kagent's KAGENT_SEND_NOT_ACCEPTED, carried as ErrorInfo
// metadata on the gRPC status, and how long it asks the caller to wait.
func notAccepted(err error) (time.Duration, bool) {
	if err == nil {
		return 0, false
	}
	for _, d := range status.Convert(err).Details() {
		info, ok := d.(*errdetails.ErrorInfo)
		if !ok || info.GetMetadata()["reason"] != "KAGENT_SEND_NOT_ACCEPTED" {
			continue
		}
		wait := 100 * time.Millisecond
		if ms, err := strconv.Atoi(info.GetMetadata()["retryAfterMs"]); err == nil && ms > 0 {
			wait = time.Duration(ms) * time.Millisecond
		}
		return wait, true
	}
	return 0, false
}

// replayFirst hands back the event sendAccepted already read before the rest of the stream.
type replayFirst struct {
	grpc.ServerStreamingClient[a2apb.StreamResponse]
	first *a2apb.StreamResponse
}

func (s *replayFirst) Recv() (*a2apb.StreamResponse, error) {
	if first := s.first; first != nil {
		s.first = nil
		return first, nil
	}
	return s.ServerStreamingClient.Recv()
}

// aggregateStream folds one turn's stream into a single result: a Message event stands alone;
// Task/StatusUpdate/ArtifactUpdate events accumulate into one Task whose artifacts are
// assembled chunk by chunk. Ends when the server closes the stream.
func aggregateStream(stream grpc.ServerStreamingClient[a2apb.StreamResponse]) (*a2apb.Task, *a2apb.Message, error) {
	var task *a2apb.Task
	artifacts := map[string]*a2apb.Artifact{}
	var order []string
	var lastMessage *a2apb.Message
	debug := os.Getenv("SESSION_ROUTER_DEBUG") != ""
	for {
		ev, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		if debug {
			// Diagnostic only (SESSION_ROUTER_DEBUG=1): what kagent actually streams for a turn.
			log.Printf("sessionrouter: a2a event %T %s", ev.GetPayload(), protojson.Format(ev))
		}
		switch p := ev.GetPayload().(type) {
		case *a2apb.StreamResponse_Message:
			lastMessage = p.Message
		case *a2apb.StreamResponse_Task:
			task = p.Task
			for _, a := range p.Task.GetArtifacts() {
				if _, seen := artifacts[a.GetArtifactId()]; !seen {
					order = append(order, a.GetArtifactId())
				}
				artifacts[a.GetArtifactId()] = a
			}
		case *a2apb.StreamResponse_StatusUpdate:
			if task == nil {
				task = &a2apb.Task{Id: p.StatusUpdate.GetTaskId(), ContextId: p.StatusUpdate.GetContextId()}
			}
			task.Status = p.StatusUpdate.GetStatus()
		case *a2apb.StreamResponse_ArtifactUpdate:
			if task == nil {
				task = &a2apb.Task{Id: p.ArtifactUpdate.GetTaskId(), ContextId: p.ArtifactUpdate.GetContextId()}
			}
			a := p.ArtifactUpdate.GetArtifact()
			if a == nil {
				continue
			}
			if existing, seen := artifacts[a.GetArtifactId()]; seen && p.ArtifactUpdate.GetAppend() {
				existing.Parts = appendParts(existing.Parts, a.GetParts())
			} else {
				if !seen {
					order = append(order, a.GetArtifactId())
				}
				artifacts[a.GetArtifactId()] = a
			}
		}
	}
	if task == nil {
		return nil, lastMessage, nil
	}
	task.Artifacts = task.Artifacts[:0]
	for _, id := range order {
		task.Artifacts = append(task.Artifacts, artifacts[id])
	}
	if lastMessage != nil && lastMessage.GetRole() == a2apb.Role_ROLE_AGENT && (task.Status == nil || task.Status.GetMessage() == nil) {
		if task.Status == nil {
			task.Status = &a2apb.TaskStatus{State: a2apb.TaskState_TASK_STATE_COMPLETED}
		}
		task.Status.Message = lastMessage
	}
	return task, nil, nil
}

// appendParts applies an append-mode artifact chunk: a text chunk following a text part is a
// streaming delta and joins it (so a reply streamed as "mockllm-echo: " + "hi" reads as one
// text part, the way every non-streaming client sees it); anything else is a new part.
func appendParts(existing, incoming []*a2apb.Part) []*a2apb.Part {
	for _, part := range incoming {
		if n := len(existing); n > 0 {
			if prev, ok := existing[n-1].GetContent().(*a2apb.Part_Text); ok {
				if next, ok := part.GetContent().(*a2apb.Part_Text); ok {
					existing[n-1] = &a2apb.Part{Content: &a2apb.Part_Text{Text: prev.Text + next.Text}}
					continue
				}
			}
		}
		existing = append(existing, part)
	}
	return existing
}

// taskToV03 renders an A2A v1 Task as the v0.3 JSON shape: status (state, its message), the
// artifacts, and the history — with the last agent message also surfaced as status.message when
// kagent left status.message empty, so a client that reads only the status sees the answer.
func taskToV03(task *a2apb.Task) map[string]any {
	result := map[string]any{"kind": "task", "id": task.GetId(), "contextId": task.GetContextId()}
	state := map[string]any{}
	if st := task.GetStatus(); st != nil {
		state["state"] = strings.ToLower(strings.TrimPrefix(st.GetState().String(), "TASK_STATE_"))
		if st.GetMessage() != nil {
			state["message"] = messageToV03(st.GetMessage())
		}
	}
	if hist := task.GetHistory(); len(hist) > 0 {
		out := make([]any, 0, len(hist))
		for _, m := range hist {
			out = append(out, messageToV03(m))
		}
		result["history"] = out
		if _, has := state["message"]; !has {
			for _, m := range slices.Backward(hist) {
				if m.GetRole() == a2apb.Role_ROLE_AGENT {
					state["message"] = messageToV03(m)
					break
				}
			}
		}
	}
	if arts := task.GetArtifacts(); len(arts) > 0 {
		out := make([]any, 0, len(arts))
		var parts []*a2apb.Part
		for _, a := range arts {
			out = append(out, map[string]any{"artifactId": a.GetArtifactId(), "name": a.GetName(), "parts": partsToV03(a.GetParts())})
			parts = append(parts, a.GetParts()...)
		}
		result["artifacts"] = out
		if _, has := state["message"]; !has && len(parts) > 0 {
			// The ADK runtime's reply IS its artifacts; give status.message the same text so a
			// v0.3 client that only reads the status sees the answer.
			state["message"] = messageToV03(&a2apb.Message{MessageId: task.GetId() + "-reply", Role: a2apb.Role_ROLE_AGENT, Parts: parts})
		}
	}
	result["status"] = state
	return result
}

func messageToV03(m *a2apb.Message) map[string]any {
	role := "agent"
	if m.GetRole() == a2apb.Role_ROLE_USER {
		role = "user"
	}
	out := map[string]any{"kind": "message", "messageId": m.GetMessageId(), "role": role, "parts": partsToV03(m.GetParts())}
	if m.GetContextId() != "" {
		out["contextId"] = m.GetContextId()
	}
	if m.GetTaskId() != "" {
		out["taskId"] = m.GetTaskId()
	}
	if md := m.GetMetadata(); md != nil {
		out["metadata"] = md.AsMap()
	}
	return out
}

func partsToV03(parts []*a2apb.Part) []any {
	out := make([]any, 0, len(parts))
	for _, p := range parts {
		switch c := p.GetContent().(type) {
		case *a2apb.Part_Text:
			out = append(out, map[string]any{"kind": "text", "text": c.Text})
		case *a2apb.Part_Data:
			out = append(out, map[string]any{"kind": "data", "data": c.Data.AsInterface()})
		default:
			out = append(out, map[string]any{"kind": "data", "data": map[string]any{"unsupported": fmt.Sprintf("%T", c)}})
		}
	}
	return out
}

func writeJSONRPCErrorID(w http.ResponseWriter, httpStatus int, id json.RawMessage, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(httpStatus)
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}})
}

// writeSSEStream relays an A2A v1 event stream as A2A v0.3 server-sent events: each event is
// one JSON-RPC 2.0 response (`data: {"jsonrpc":"2.0","id":…,"result":<event>}`) whose result is a
// v0.3 Task, TaskStatusUpdateEvent (`kind: status-update`), TaskArtifactUpdateEvent
// (`kind: artifact-update`) or Message, with the client's contextId restored on every event
// (the AgentInstance owns kagent's own context id, exactly as in message/send). The stream ends
// at EOF or after a final status update — synthesized after a terminal Task, since A2A v1
// streams carry no `final` flag.
func writeSSEStream(
	w http.ResponseWriter, stream grpc.ServerStreamingClient[a2apb.StreamResponse], first *a2apb.StreamResponse, id json.RawMessage, contextID string,
) error {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	emit := func(result map[string]any) error {
		if contextID != "" {
			result["contextId"] = contextID
		}
		frame, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", frame); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}
	ev := first
	for {
		if ev == nil {
			var err error
			ev, err = stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				// The stream broke mid-way: tell the client as a JSON-RPC error event rather than
				// closing silently, so it can distinguish "done" from "lost".
				_ = emitError(w, flusher, id, -32000, "session router: kagent stream ended: "+err.Error())
				return err
			}
		}
		current := ev
		ev = nil
		var result map[string]any
		final := false
		var closing map[string]any
		switch p := current.GetPayload().(type) {
		case *a2apb.StreamResponse_Task:
			result = taskToV03(p.Task)
			// A2A v1 has no `final` flag: a stream ends at a terminal state, and kagent 1.0.0-alpha4
			// ends one with the terminal Task itself rather than a status update (found on the
			// kind gate). A v0.3 client waits for a final status-update, so it gets one after it.
			if isFinalState(p.Task.GetStatus().GetState()) {
				final = true
				closing = statusUpdateToV03(&a2apb.TaskStatusUpdateEvent{TaskId: p.Task.GetId(), ContextId: p.Task.GetContextId(), Status: p.Task.GetStatus()})
			}
		case *a2apb.StreamResponse_Message:
			result = messageToV03(p.Message)
		case *a2apb.StreamResponse_StatusUpdate:
			result = statusUpdateToV03(p.StatusUpdate)
			final = isFinalState(p.StatusUpdate.GetStatus().GetState())
		case *a2apb.StreamResponse_ArtifactUpdate:
			result = artifactUpdateToV03(p.ArtifactUpdate)
		default:
			continue
		}
		if err := emit(result); err != nil {
			return err
		}
		if closing != nil {
			if err := emit(closing); err != nil {
				return err
			}
		}
		if final {
			return nil
		}
	}
}

func emitError(w http.ResponseWriter, flusher http.Flusher, id json.RawMessage, code int, msg string) error {
	frame, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "data: %s\n\n", frame)
	if flusher != nil {
		flusher.Flush()
	}
	return err
}

// isFinalState mirrors the A2A v0.3 rule for a TaskStatusUpdateEvent's `final` flag.
func isFinalState(s a2apb.TaskState) bool {
	switch s {
	case a2apb.TaskState_TASK_STATE_COMPLETED, a2apb.TaskState_TASK_STATE_FAILED, a2apb.TaskState_TASK_STATE_CANCELED, a2apb.TaskState_TASK_STATE_REJECTED:
		return true
	}
	return false
}

// statusUpdateToV03 renders a TaskStatusUpdateEvent in the v0.3 SSE shape.
func statusUpdateToV03(u *a2apb.TaskStatusUpdateEvent) map[string]any {
	state := map[string]any{}
	if st := u.GetStatus(); st != nil {
		state["state"] = strings.ToLower(strings.TrimPrefix(st.GetState().String(), "TASK_STATE_"))
		if st.GetMessage() != nil {
			state["message"] = messageToV03(st.GetMessage())
		}
	}
	return map[string]any{
		"kind": "status-update", "taskId": u.GetTaskId(), "contextId": u.GetContextId(),
		"status": state, "final": isFinalState(u.GetStatus().GetState()),
	}
}

// artifactUpdateToV03 renders a TaskArtifactUpdateEvent in the v0.3 SSE shape.
func artifactUpdateToV03(u *a2apb.TaskArtifactUpdateEvent) map[string]any {
	a := u.GetArtifact()
	return map[string]any{
		"kind": "artifact-update", "taskId": u.GetTaskId(), "contextId": u.GetContextId(),
		"artifact":  map[string]any{"artifactId": a.GetArtifactId(), "name": a.GetName(), "parts": partsToV03(a.GetParts())},
		"append":    u.GetAppend(),
		"lastChunk": u.GetLastChunk(),
	}
}

// writeSSEStreamV1 relays an A2A v1 event stream as A2A v1.0 JSON-RPC server-sent events: each
// event one JSON-RPC 2.0 response whose result is the event's protobuf JSON, with the
// conversation's contextId. The stream ends at EOF or after a terminal Task or status update
// (v1.0 has no `final` flag).
func writeSSEStreamV1(
	w http.ResponseWriter, stream grpc.ServerStreamingClient[a2apb.StreamResponse], first *a2apb.StreamResponse, call bridgeCall,
) error {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	for ev := first; ; {
		if ev == nil {
			var err error
			if ev, err = stream.Recv(); err == io.EOF {
				return nil
			} else if err != nil {
				_ = emitError(w, flusher, call.rpc.ID, -32000, "session router: kagent stream ended: "+err.Error())
				return err
			}
		}
		final := false
		switch p := ev.GetPayload().(type) {
		case *a2apb.StreamResponse_Task:
			final = isFinalState(p.Task.GetStatus().GetState())
		case *a2apb.StreamResponse_StatusUpdate:
			final = isFinalState(p.StatusUpdate.GetStatus().GetState())
		}
		frame, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": call.rpc.ID, "result": call.v1(ev)})
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", frame); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		if final {
			return nil
		}
		ev = nil
	}
}
