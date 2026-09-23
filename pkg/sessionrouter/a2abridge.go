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
	"net/http"
	"strings"
	"sync"
	"time"

	a2apb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// The kagent 1.0 A2A bridge (item 3, S7). A kagent v1alpha3 agent has no HTTP endpoint: its
// AgentInstance is reached over A2A v1.0 **gRPC** on the kagent controller, addressed by the
// x-kagent-agent-instance-id metadata and scoped to the principal that created it. This
// platform's clients, gateway and conformance suite speak A2A v0.3 JSON-RPC over HTTP. The
// bridge translates one to the other for a single method — message/send, the one the Agent
// Runtime Contract requires — and reports everything else as JSON-RPC "method not found"
// rather than pretending: streaming, task queries and cancellation are not bridged.

// Metadata keys kagent's gateway reads.
const (
	InstanceIDHeader = "x-kagent-agent-instance-id"
	PrincipalHeader  = "x-user-id"
)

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

// jsonrpcRequest is the v0.3 envelope the bridge accepts.
type jsonrpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  struct {
		Message struct {
			Role      string `json:"role"`
			MessageID string `json:"messageId"`
			ContextID string `json:"contextId"`
			Parts     []struct {
				Kind string          `json:"kind"`
				Text string          `json:"text"`
				Data json.RawMessage `json:"data"`
			} `json:"parts"`
		} `json:"message"`
	} `json:"params"`
}

// serveGRPC handles one HTTP JSON-RPC request against the session's AgentInstance.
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
	if rpc.Method != "message/send" {
		writeJSONRPCErrorID(w, http.StatusOK, rpc.ID, -32601, "method not found: "+rpc.Method+" (the kagent v1 bridge carries message/send only)")
		return
	}

	msg := &a2apb.Message{
		MessageId: rpc.Params.Message.MessageID,
		ContextId: rpc.Params.Message.ContextID,
		Role:      a2apb.Role_ROLE_USER,
	}
	if msg.MessageId == "" {
		msg.MessageId = fmt.Sprintf("m-%d", time.Now().UnixNano())
	}
	for _, p := range rpc.Params.Message.Parts {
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
	ctx = metadata.AppendToOutgoingContext(ctx, InstanceIDHeader, target.InstanceID, PrincipalHeader, principal)
	resp, err := client.SendMessage(ctx, &a2apb.SendMessageRequest{Message: msg})
	if err != nil {
		switch status.Code(err) {
		case codes.NotFound, codes.FailedPrecondition, codes.Unavailable:
			w.Header().Set("Retry-After", "5")
			WriteJSONRPCError(w, http.StatusServiceUnavailable, -32000,
				"session router: kagent instance "+target.InstanceID+" not ready: "+status.Convert(err).Message())
		case codes.PermissionDenied, codes.Unauthenticated:
			WriteJSONRPCError(w, http.StatusBadGateway, -32000,
				fmt.Sprintf("session router: kagent refused principal %q for instance %s: %s", principal, target.InstanceID, status.Convert(err).Message()))
		default:
			WriteJSONRPCError(w, http.StatusBadGateway, -32000, "session router: kagent SendMessage: "+err.Error())
		}
		return
	}

	var result map[string]any
	switch payload := resp.GetPayload().(type) {
	case *a2apb.SendMessageResponse_Message:
		result = messageToV03(payload.Message)
	case *a2apb.SendMessageResponse_Task:
		task := payload.Task
		result = map[string]any{"kind": "task", "id": task.GetId(), "contextId": task.GetContextId()}
		if st := task.GetStatus(); st != nil {
			state := map[string]any{"state": strings.ToLower(strings.TrimPrefix(st.GetState().String(), "TASK_STATE_"))}
			if st.GetMessage() != nil {
				state["message"] = messageToV03(st.GetMessage())
			}
			result["status"] = state
		}
		if arts := task.GetArtifacts(); len(arts) > 0 {
			out := make([]any, 0, len(arts))
			for _, a := range arts {
				out = append(out, map[string]any{"artifactId": a.GetArtifactId(), "name": a.GetName(), "parts": partsToV03(a.GetParts())})
			}
			result["artifacts"] = out
		}
	default:
		WriteJSONRPCError(w, http.StatusBadGateway, -32000, "session router: kagent returned an empty A2A response")
		return
	}
	// Keep the client's contextId when kagent's instance reports its own: kagent routes by
	// instance, and our session broker keyed the session on the client's id.
	if rpc.Params.Message.ContextID != "" {
		result["contextId"] = rpc.Params.Message.ContextID
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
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
