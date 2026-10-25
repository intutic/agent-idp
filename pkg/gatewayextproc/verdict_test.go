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
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

type fakeVerdicts struct {
	got    []Verdict
	caller Caller
	err    error
}

func (f *fakeVerdicts) Decide(_ context.Context, caller Caller, namespace, agent string, v Verdict) error {
	if namespace != "team-a" || agent != "planner" {
		return errors.New("wrong agent")
	}
	f.got, f.caller = append(f.got, v), caller
	return f.err
}

const v03Verdict = `{"jsonrpc":"2.0","id":7,"method":"message/send","params":{"message":{"kind":"message","role":"user","messageId":"m",
"taskId":"agentidp:s:t1","contextId":"c","parts":[{"kind":"data","data":{"agentidp.approval":
{"namespace":"team-a","name":"ar-1","verdict":"approve","comment":"ok"}}}]}}}`

func TestApprovalVerdict(t *testing.T) {
	v, id, method, task, ctx, ok := approvalVerdict([]byte(v03Verdict))
	want := Verdict{Namespace: "team-a", Name: "ar-1", Verdict: "Approve", Comment: "ok"}
	if !ok || v != want || string(id) != "7" ||
		method != "message/send" || task != "agentidp:s:t1" || ctx != "c" {
		t.Fatalf("v0.3: %+v %s %s %s %s %v", v, id, method, task, ctx, ok)
	}
	v1 := `{"jsonrpc":"2.0","id":"x","method":"SendStreamingMessage","params":{"message":{"role":"ROLE_USER","messageId":"m","taskId":"t",
"parts":[{"data":{"data":{"agentidp.approval":{"namespace":"n","name":"a","verdict":"DENY"}}}}]}}}`
	if v, _, _, _, _, ok := approvalVerdict([]byte(v1)); !ok || v.Verdict != "Deny" || v.Name != "a" {
		t.Fatalf("v1.0: %+v %v", v, ok)
	}
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"message/send","params":{"message":{"parts":[{"kind":"text","text":"approve"}]}}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tasks/get","params":{"id":"t"}}`,
		`not json`,
	} {
		if _, _, _, _, _, ok := approvalVerdict([]byte(body)); ok {
			t.Errorf("%s read as a verdict", body)
		}
	}
}

func TestAnswerVerdict(t *testing.T) {
	f := &fakeVerdicts{}
	s := &Server{Verdicts: f}
	state := &streamState{namespace: "team-a", name: "planner", caller: Caller{Issuer: "https://k8s", Subject: "system:serviceaccount:team-a:ops"}}

	resp, ok := s.answerVerdict(context.Background(), state, []byte(v03Verdict))
	if !ok || len(f.got) != 1 || f.caller != state.caller {
		t.Fatalf("decided %+v as %+v (%v)", f.got, f.caller, ok)
	}
	body := resp.GetImmediateResponse().GetBody()
	var reply struct {
		ID     int `json:"id"`
		Result struct {
			Kind, ID string
			Status   struct {
				State   string
				Message struct {
					Parts    []struct{ Text string }
					Metadata map[string]map[string]string
				}
			}
		}
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.ID != 7 || reply.Result.Kind != "task" || reply.Result.ID != "agentidp:s:t1" || reply.Result.Status.State != "input-required" ||
		reply.Result.Status.Message.Metadata[ApprovalKey]["by"] != "system:serviceaccount:team-a:ops" {
		t.Errorf("answer %s", body)
	}

	// Streamed: the same answer as one event.
	stream := strings.Replace(v03Verdict, "message/send", "message/stream", 1)
	resp, _ = s.answerVerdict(context.Background(), state, []byte(stream))
	if b := string(resp.GetImmediateResponse().GetBody()); !strings.HasPrefix(b, "data: ") || !strings.Contains(b, `"final":true`) ||
		!strings.Contains(b, `"kind":"status-update"`) {
		t.Errorf("streamed answer %q", b)
	}

	// Refused: a JSON-RPC error saying why; the agent never sees it either way.
	f.err = errors.New("ops may not decide approvals in team-a")
	resp, _ = s.answerVerdict(context.Background(), state, []byte(v03Verdict))
	if b := string(resp.GetImmediateResponse().GetBody()); !strings.Contains(b, `"code":-32602`) || !strings.Contains(b, "may not decide") {
		t.Errorf("refusal %s", b)
	}
	noTask := strings.Replace(v03Verdict, `"taskId":"agentidp:s:t1",`, "", 1)
	resp, _ = s.answerVerdict(context.Background(), state, []byte(noTask))
	if b := string(resp.GetImmediateResponse().GetBody()); !strings.Contains(b, "taskId") {
		t.Errorf("no task: %s", b)
	}
	// Without Verdicts, a verdict is just a message for the agent.
	if _, ok := (&Server{}).answerVerdict(context.Background(), state, []byte(v03Verdict)); ok {
		t.Error("answered without Verdicts")
	}
}
