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

package apiserver

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"

	"connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/gatewayextproc"
	"github.com/intutic/agent-idp/pkg/platformpb"
	"github.com/intutic/agent-idp/pkg/platformpb/platformpbconnect"
)

// fakeBroker opens a conversation as the gateway's broker does: one AgentSession per agent and
// contextId, owned by its first caller.
type fakeBroker struct{}

func (fakeBroker) EnsureSession(ctx context.Context, namespace, agent, contextID string, caller gatewayextproc.Caller) (string, error) {
	name := platformv1beta1.AgentSessionName(agent, contextID)
	existing := &platformv1beta1.AgentSession{}
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, existing); err == nil {
		if o := existing.Spec.Caller; o != nil && (o.Issuer != caller.Issuer || o.Subject != caller.Subject) {
			return "", gatewayextproc.ErrOtherCaller
		}
		return name, nil
	}
	s := &platformv1beta1.AgentSession{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: platformv1beta1.AgentSessionSpec{AgentRef: agent, ContextID: contextID}}
	if !caller.IsZero() {
		s.Spec.Caller = &platformv1beta1.AgentSessionCaller{Issuer: caller.Issuer, Subject: caller.Subject}
	}
	return name, k8sClient.Create(ctx, s)
}

// jwtFor is a token shaped like a JWT for sub (the stub authenticator does the checking).
func jwtFor(sub string) string {
	payload, _ := json.Marshal(map[string]string{"iss": "https://issuer.test", "sub": sub})
	return "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

var _ = Describe("API server conversations", func() {
	tokens := map[string]*User{}
	var gatewayCalls []string
	var serveGateway func(w http.ResponseWriter, r *http.Request)
	// The gateway: it takes the callers' own tokens, and its agent answers one streamed turn.
	var gateway *httptest.Server
	BeforeEach(func() {
		gateway = httptest.NewServer(http.HandlerFunc(serveGateway))
		DeferCleanup(gateway.Close)
	})
	serveGateway = func(w http.ResponseWriter, r *http.Request) {
		if tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "); tokens[tok] == nil || strings.HasPrefix(tok, "refused") {
			http.Error(w, "jwt", http.StatusUnauthorized)
			return
		}
		var req struct {
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		gatewayCalls = append(gatewayCalls, r.URL.Path+" "+req.Method)
		switch req.Method {
		case "message/stream":
			msg := req.Params["message"].(map[string]any)
			w.Header().Set("Content-Type", "text/event-stream")
			for _, ev := range []string{
				`{"kind":"task","id":"agentidp:s:t1","contextId":"{ctx}","status":{"state":"submitted"}}`,
				`{"kind":"status-update","taskId":"agentidp:s:t1","status":{"state":"working","message":{"parts":[{"kind":"text","text":"pondering"}],"metadata":{"agentidp.event":"thinking","agentidp.seq":1}}}}`,
				`{"kind":"artifact-update","taskId":"agentidp:s:t1","artifact":{"parts":[{"kind":"text","text":"echo: {text}"}]}}`,
				`{"kind":"status-update","taskId":"agentidp:s:t1","final":true,"status":{"state":"completed"}}`,
			} {
				text, _ := msg["parts"].([]any)[0].(map[string]any)["text"].(string)
				ev = strings.NewReplacer("{ctx}", fmt.Sprint(msg["contextId"]), "{text}", text).Replace(ev)
				_, _ = fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":%s}\n\n", ev)
			}
		case "tasks/get", "tasks/cancel":
			state := map[string]string{"tasks/get": "completed", "tasks/cancel": "canceled"}[req.Method]
			if req.Params["id"] != "agentidp:s:t1" {
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32001,"message":"task not found"}}`)
				return
			}
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"kind":"task","id":"agentidp:s:t1","status":{"state":%q},"artifacts":[{"parts":[{"kind":"text","text":"the answer"}]}]}}`, state)
		}
	}

	newServer := func() *Server {
		httpClient, err := rest.HTTPClientFor(cfg)
		Expect(err).NotTo(HaveOccurred())
		mapper, err := apiutil.NewDynamicRESTMapper(cfg, httpClient)
		Expect(err).NotTo(HaveOccurred())
		return &Server{
			Config: cfg, Scheme: scheme.Scheme, Mapper: mapper,
			Client: k8sClient, Sessions: fakeBroker{}, GatewayURL: gateway.URL, GatewayAudience: "agentidp-gateway",
			Authenticate: func(_ context.Context, token string) (*User, error) {
				if u, ok := tokens[token]; ok {
					return u, nil
				}
				return nil, errors.New("unknown token")
			},
		}
	}
	call := func(srv *httptest.Server, method, token, path, body string) (int, string) {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	setup := func() (string, string, string) {
		ns := uniqueName("conv")
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "helper", Namespace: ns},
			Spec: platformv1beta1.ManagedAgentSpec{
				Harness: platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeDeclarative},
				Model:   platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendExternalAPI, Provider: "openai", Model: "gpt-x"},
			},
		})).To(Succeed())
		owner, other := uniqueName("owner"), uniqueName("other")
		tokens[jwtFor(owner)], tokens[jwtFor(other)] = &User{Name: owner}, &User{Name: other}
		for _, u := range []string{owner, other} {
			role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: uniqueName("role"), Namespace: ns}, Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{platformv1beta1.GroupVersion.Group}, Resources: []string{"managedagents", "agentsessions"}, Verbs: []string{"get", "list"},
			}}}
			if u == owner {
				role.Rules[0].Verbs = append(role.Rules[0].Verbs, "create")
			}
			Expect(k8sClient.Create(ctx, role)).To(Succeed())
			Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: role.Name, Namespace: ns},
				RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
				Subjects: []rbacv1.Subject{{Kind: rbacv1.UserKind, Name: u}}})).To(Succeed())
		}
		return ns, jwtFor(owner), jwtFor(other)
	}

	It("opens a conversation for a caller who may, streams its turns through the gateway, and ends it for its owner", func() {
		ns, owner, other := setup()
		srv := httptest.NewServer(newServer().Handler())
		DeferCleanup(srv.Close)

		By("only a caller who may create agentsessions opens one")
		status, body := call(srv, http.MethodPost, other, "/api/v1/sessions", `{"namespace":"`+ns+`","agent":"helper"}`)
		Expect(status).To(Equal(http.StatusForbidden), body)
		status, body = call(srv, http.MethodPost, owner, "/api/v1/sessions", `{"namespace":"`+ns+`","agent":"helper","contextId":"c1"}`)
		Expect(status).To(Equal(http.StatusCreated), body)
		var session SessionSummary
		Expect(json.Unmarshal([]byte(body), &session)).To(Succeed())
		Expect(session.Agent).To(Equal("helper"))
		Expect(session.ContextID).To(Equal("c1"))
		live := &platformv1beta1.AgentSession{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: session.Name}, live)).To(Succeed())
		Expect(live.Spec.Caller).NotTo(BeNil())
		Expect(live.Spec.Caller.Subject).To(HavePrefix("owner-"), "owned by the caller, as the gateway records it")

		By("a turn streams its task's events, the caller's own token at the gateway")
		status, body = call(srv, http.MethodPost, owner, "/api/v1/sessions/"+ns+"/"+session.Name+"/messages", `{"text":"hello"}`)
		Expect(status).To(Equal(http.StatusOK), body)
		var events []TaskEvent
		sc := bufio.NewScanner(strings.NewReader(body))
		for sc.Scan() {
			if line, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var ev TaskEvent
				Expect(json.Unmarshal([]byte(line), &ev)).To(Succeed())
				events = append(events, ev)
			}
		}
		Expect(events).To(HaveLen(4))
		Expect(events[1].Kind).To(Equal("thinking"))
		Expect(events[1].Text).To(Equal("pondering"))
		Expect(events[1].Seq).To(BeEquivalentTo(1))
		Expect(events[2].Kind).To(Equal("artifact"))
		Expect(events[2].Text).To(Equal("echo: hello"))
		Expect(events[3].State).To(Equal("completed"))
		Expect(events[3].Final).To(BeTrue())
		Expect(gatewayCalls).To(ContainElement("/a2a/" + ns + "/helper/ message/stream"))

		By("its task can be read and cancelled; an unknown one is a 404")
		status, body = call(srv, http.MethodGet, owner, "/api/v1/sessions/"+ns+"/"+session.Name+"/tasks/agentidp:s:t1", "")
		Expect(status).To(Equal(http.StatusOK), body)
		Expect(body).To(ContainSubstring(`"state":"completed"`))
		Expect(body).To(ContainSubstring(`"text":"the answer"`))
		status, body = call(srv, http.MethodPost, owner, "/api/v1/sessions/"+ns+"/"+session.Name+"/tasks/agentidp:s:t1/cancel", "")
		Expect(status).To(Equal(http.StatusOK), body)
		Expect(body).To(ContainSubstring(`"state":"canceled"`))
		status, _ = call(srv, http.MethodGet, owner, "/api/v1/sessions/"+ns+"/"+session.Name+"/tasks/agentidp:s:nope", "")
		Expect(status).To(Equal(http.StatusNotFound))

		By("its usage is reported under the agent's model")
		status, body = call(srv, http.MethodGet, owner, "/api/v1/sessions/"+ns+"/"+session.Name+"/usage", "")
		Expect(status).To(Equal(http.StatusOK), body)
		Expect(body).To(ContainSubstring(`"model":"gpt-x"`))

		By("someone else may not end it; its owner may, and then it takes no more turns")
		status, body = call(srv, http.MethodPost, other, "/api/v1/sessions/"+ns+"/"+session.Name+"/end", "")
		Expect(status).To(Equal(http.StatusForbidden), body)
		status, body = call(srv, http.MethodPost, owner, "/api/v1/sessions/"+ns+"/"+session.Name+"/end", "")
		Expect(status).To(Equal(http.StatusOK), body)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: session.Name}, live)).To(Succeed())
		Expect(live.Status.EndedAt).NotTo(BeNil())
		status, _ = call(srv, http.MethodPost, owner, "/api/v1/sessions/"+ns+"/"+session.Name+"/messages", `{"text":"again"}`)
		Expect(status).To(Equal(http.StatusConflict))
	})

	It("says which token the gateway wants when it refuses the caller's", func() {
		ns, owner, _ := setup()
		srv := httptest.NewServer(newServer().Handler())
		DeferCleanup(srv.Close)
		// A token the API accepts and the gateway does not (one for the API's own audience).
		refused := "refused-" + owner
		tokens[refused] = tokens[owner]
		status, body := call(srv, http.MethodPost, refused, "/api/v1/sessions", `{"namespace":"`+ns+`","agent":"helper","contextId":"c2"}`)
		Expect(status).To(Equal(http.StatusCreated), body)
		var session SessionSummary
		Expect(json.Unmarshal([]byte(body), &session)).To(Succeed())
		status, body = call(srv, http.MethodPost, refused, "/api/v1/sessions/"+ns+"/"+session.Name+"/messages", `{"text":"hi"}`)
		Expect(status).To(Equal(http.StatusUnauthorized), body)
		Expect(body).To(ContainSubstring("--audience agentidp-gateway"))
	})

	It("serves the same over gRPC: a streamed turn", func() {
		ns, owner, _ := setup()
		h := httptest.NewUnstartedServer(newServer().Handler())
		h.EnableHTTP2 = true
		h.StartTLS()
		DeferCleanup(h.Close)
		c := platformpbconnect.NewPlatformServiceClient(h.Client(), h.URL, connect.WithGRPC())
		auth := func(r interface{ Header() http.Header }) { r.Header().Set("Authorization", "Bearer "+owner) }
		create := connect.NewRequest(&platformpb.CreateSessionRequest{Namespace: ns, Agent: "helper"})
		auth(create)
		session, err := c.CreateSession(ctx, create)
		Expect(err).NotTo(HaveOccurred())
		Expect(session.Msg.GetContextId()).NotTo(BeEmpty(), "a new context when none is given")
		send := connect.NewRequest(&platformpb.SendMessageRequest{Namespace: ns, Session: session.Msg.GetName(), Text: "hey"})
		auth(send)
		stream, err := c.SendMessage(ctx, send)
		Expect(err).NotTo(HaveOccurred())
		var kinds []string
		for stream.Receive() {
			kinds = append(kinds, stream.Msg().GetKind())
		}
		Expect(stream.Err()).NotTo(HaveOccurred())
		Expect(kinds).To(Equal([]string{"status", "thinking", "artifact", "status"}))
	})
})
