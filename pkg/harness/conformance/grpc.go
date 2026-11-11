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

package conformance

// The gRPC check (ARC-13) is the one part of the checker outside the Go standard library, so it
// lives here alone: hack/gen-arc-check.py flattens every other file of the package into the
// single-file checker, which therefore runs without ARC-13.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	a2apb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

func init() { grpcCheck = checkGRPC }

// checkGRPC sends a SendMessage over the A2A v1.0 gRPC binding at addr, plaintext.
func checkGRPC(ctx context.Context, addr, prompt string) error {
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	// a2a-go 2.7 servers read a call without A2A-Version as 0.3 and refuse v1.0 methods.
	ctx = metadata.AppendToOutgoingContext(ctx, a2a.SvcParamVersion, string(a2a.Version))
	resp, err := a2apb.NewA2AServiceClient(conn).SendMessage(ctx, &a2apb.SendMessageRequest{Message: &a2apb.Message{
		MessageId: "arc-probe-13", Role: a2apb.Role_ROLE_USER,
		Parts: []*a2apb.Part{{Content: &a2apb.Part_Text{Text: prompt}}},
	}})
	if err != nil {
		return fmt.Errorf("gRPC SendMessage to %s: %w", addr, err)
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	if msg := resp.GetMessage(); msg != nil {
		for _, p := range msg.GetParts() {
			if strings.TrimSpace(p.GetText()) != "" {
				return nil
			}
		}
	}
	if task := resp.GetTask(); task != nil {
		for _, a := range task.GetArtifacts() {
			for _, p := range a.GetParts() {
				if strings.TrimSpace(p.GetText()) != "" {
					return nil
				}
			}
		}
	}
	return fmt.Errorf("gRPC reply carries no agent text: %.200s", raw)
}
