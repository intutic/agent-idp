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

package gatewayextproc

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// SessionHeader is the request header this hook injects once a session is resolved. The
// guardian sidecar (pkg/guardrails/intuticshim) forwards it into LiteLLM's
// spend_logs_metadata, which pkg/metering reads back as the session on every usage row; on
// kagent 1.0 the session travels in the per-session key's alias instead (Part 1 S4), and
// the session router uses the header to pick the session's instance.
const SessionHeader = "x-agentidp-session"

// AgentHeader is set alongside SessionHeader (M5b): "<namespace>/<agent name>", the identity
// the HTTPRoute's path rewrite strips before the request reaches an upstream. The session
// router next to this hook needs it to find the AgentSession named by SessionHeader — a
// session name alone is only unique within its namespace.
const AgentHeader = "x-agentidp-agent"

// Caller is the identity the gateway verified for a request: the iss and sub of the caller's
// JWT, which agentgateway validated and handed this hook in the extProc policy's
// metadataContext (MetadataNamespace). Zero when the gateway authenticates no one.
type Caller struct {
	Issuer  string
	Subject string
}

// IsZero reports an unauthenticated request.
func (c Caller) IsZero() bool { return c.Subject == "" }

// String is "<subject> (<issuer>)", how decision logs and refusals name a caller.
func (c Caller) String() string {
	if c.IsZero() {
		return ""
	}
	return c.Subject + " (" + c.Issuer + ")"
}

// MetadataNamespace is the metadataContext namespace the chart's extProc policy fills with the
// validated JWT's claims: "issuer" (jwt.iss) and "subject" (jwt.sub).
const MetadataNamespace = "agentidp"

// ErrOtherCaller is the one broker answer that stops a request: the conversation it continues
// was opened by a different caller. A conversation is its caller's — its history, its sandbox,
// its tasks — so a contextId or task id alone never reaches it.
var ErrOtherCaller = errors.New("the conversation belongs to another caller")

// SessionBroker mints (or looks up) the AgentSession governing one (namespace, agentName,
// contextID) triple — see api/v1beta1's AgentSession.spec.contextId doc for the identity
// contract (exactly one AgentSession per first-seen pair) — recording the caller that opened
// it. Every error but ErrOtherCaller means "no session header this pass", never "block the
// request": minting a session is an observability side effect, so it fails open. Ownership is
// the exception: a session whose recorded caller differs from the request's is refused
// (ErrOtherCaller). A session opened without a caller, or a request without one, is never
// refused: there is no identity to compare.
type SessionBroker interface {
	EnsureSession(ctx context.Context, namespace, agentName, contextID string, caller Caller) (sessionName string, err error)
	// CheckCaller answers ErrOtherCaller when session was opened by someone other than caller
	// (a task call names its session through the scoped task id).
	CheckCaller(ctx context.Context, namespace, session string, caller Caller) error
}

// a2aRequestEnvelope is the minimal subset of an A2A JSON-RPC request this hook reads — see
// https://a2a-protocol.org (context ID semantics: a client MAY supply params.message.contextId
// to continue an existing conversation; when absent, an agent MAY generate one and MUST return
// it in the response — this hook does both). A send carries the message; a task call, the
// task's id.
type a2aRequestEnvelope struct {
	Method string `json:"method"`
	Params struct {
		ID string `json:"id"`
		// TaskID names the task of a push-config call (v1.0, and v0.3's set).
		TaskID  string `json:"taskId"`
		Message struct {
			ContextID string `json:"contextId"`
		} `json:"message"`
	} `json:"params"`
}

// sendMethods start or continue a conversation, in A2A v0.3 and v1.0: each is keyed on its
// message's contextId (the streaming ones are the same conversation over SSE).
var sendMethods = map[string]bool{
	"message/send": true, "message/stream": true,
	"SendMessage": true, "SendStreamingMessage": true,
}

// taskMethods address a task by params.id, in A2A v0.3 and v1.0, or (the push-config calls)
// by params.taskId.
var taskMethods = map[string]bool{
	"tasks/get": true, "tasks/cancel": true, "tasks/resubscribe": true,
	"GetTask": true, "CancelTask": true, "SubscribeToTask": true,
	"tasks/pushNotificationConfig/set": true, "tasks/pushNotificationConfig/get": true,
	"tasks/pushNotificationConfig/list": true, "tasks/pushNotificationConfig/delete": true,
	"CreateTaskPushNotificationConfig": true, "GetTaskPushNotificationConfig": true,
	"ListTaskPushNotificationConfigs": true, "DeleteTaskPushNotificationConfig": true,
}

// extractContextID reads params.message.contextId from an A2A send (any version).
// isMessageSend is false for any other method, malformed JSON, or a response body accidentally
// passed here — callers must not treat that as an error, only as "nothing to do."
func extractContextID(body []byte) (contextID string, isMessageSend bool) {
	var req a2aRequestEnvelope
	if err := json.Unmarshal(body, &req); err != nil || !sendMethods[req.Method] {
		return "", false
	}
	return req.Params.Message.ContextID, true
}

// sendMethod is the method of an A2A send (any version); ok is false for anything else.
func sendMethod(body []byte) (method string, ok bool) {
	var req a2aRequestEnvelope
	if err := json.Unmarshal(body, &req); err != nil || !sendMethods[req.Method] {
		return "", false
	}
	return req.Method, true
}

// scopedTaskIDPrefix marks a task id the session router scoped to a session; it must match
// pkg/sessionrouter.TaskIDPrefix and its "<prefix><session>:<id>" form (duplicated, not
// imported, like the header names).
const scopedTaskIDPrefix = "agentidp:"

// scopedTaskSession returns the session a task call's scoped task id names (see
// pkg/sessionrouter's taskscope.go): a session-scoped agent's task lives in one session's
// sandbox, and the id is how the call finds it again. ok is false for any other request.
func scopedTaskSession(body []byte) (session string, ok bool) {
	var req a2aRequestEnvelope
	if err := json.Unmarshal(body, &req); err != nil || !taskMethods[req.Method] {
		return "", false
	}
	id := req.Params.ID
	if req.Params.TaskID != "" {
		id = req.Params.TaskID
	}
	rest, found := strings.CutPrefix(id, scopedTaskIDPrefix)
	if !found {
		return "", false
	}
	session, raw, _ := strings.Cut(rest, ":")
	if session == "" || raw == "" {
		return "", false
	}
	return session, true
}

// injectRequestContextID sets params.message.contextId on a message/send or message/stream
// request body that carried none, so the upstream sees (and echoes, per ARC §3) the id the
// gateway minted — which is what lets the response phase stay out of the way of a streamed
// reply. It returns body unchanged when it cannot be parsed or already carries an id.
func injectRequestContextID(body []byte, contextID string) []byte {
	var envelope map[string]any
	if err := json.Unmarshal(body, &envelope); err != nil {
		return body
	}
	params, _ := envelope["params"].(map[string]any)
	if params == nil {
		return body
	}
	message, _ := params["message"].(map[string]any)
	if message == nil {
		return body
	}
	if id, _ := message["contextId"].(string); id != "" {
		return body
	}
	message["contextId"] = contextID
	out, err := json.Marshal(envelope)
	if err != nil {
		return body
	}
	return out
}

// resultObject returns the object of an A2A reply that carries its contextId: the result
// itself in v0.3 (a Message or Task), the message or task under it in v1.0
// ({"message": ...} or {"task": ...}).
func resultObject(envelope map[string]any) (map[string]any, bool) {
	result, ok := envelope["result"].(map[string]any)
	if !ok {
		return nil, false
	}
	for _, key := range []string{"message", "task"} {
		if inner, ok := result[key].(map[string]any); ok {
			return inner, true
		}
	}
	return result, true
}

// injectContextID sets the reply's contextId in an A2A JSON-RPC response body when the field
// isn't already present, per the A2A spec's "MUST be included in the response" rule for a
// server-generated context ID. Best-effort: a response body this can't parse as the
// expected {"result": {...}} envelope is returned unchanged (nil) rather than erroring —
// a response shape this hook doesn't recognize is the harness's concern, not something
// worth blocking or corrupting the response over.
func injectContextID(body []byte, contextID string) []byte {
	var envelope map[string]any
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil
	}
	result, ok := resultObject(envelope)
	if !ok {
		return nil
	}
	if _, present := result["contextId"]; present {
		return nil
	}
	result["contextId"] = contextID
	out, err := json.Marshal(envelope)
	if err != nil {
		return nil
	}
	return out
}

// responseContextID reads result.contextId back off an A2A response body, when present —
// the read-side counterpart to injectContextID's write-side check, used to detect an
// upstream agent that mints its OWN context ID independently of the request (found live,
// Aug 2026: kagent's ADK backend always stamps its own contextId into the response,
// regardless of whether the inbound request supplied one — a genuinely different behavior
// from images/harness-echo and harness-chat, which only ever carry whatever this hook
// injects). ok is false for anything this can't parse as the expected envelope, or where
// contextId is absent/empty — both mean "nothing authoritative to read back."
func responseContextID(body []byte) (contextID string, ok bool) {
	var envelope map[string]any
	if err := json.Unmarshal(body, &envelope); err != nil {
		return "", false
	}
	result, isMap := resultObject(envelope)
	if !isMap {
		return "", false
	}
	id, isString := result["contextId"].(string)
	if !isString || id == "" {
		return "", false
	}
	return id, true
}

// newContextID generates a server-assigned context ID for a request that didn't supply
// one — same UUIDv4-shaped format images/harness-echo's own newID() already uses for
// message IDs, for one consistent opaque-identifier convention across this codebase's A2A
// surface.
func newContextID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
