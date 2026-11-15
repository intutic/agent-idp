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

package sandboxserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/intutic/agent-idp/pkg/sandboxexec"
	"github.com/intutic/agent-idp/pkg/substrate"
)

// DaemonError is a call the sandbox's daemon refused, with its status.
type DaemonError struct {
	Status int
	Msg    string
}

func (e *DaemonError) Error() string {
	return fmt.Sprintf("the sandbox answered %d: %s", e.Status, e.Msg)
}

// DaemonClient reaches sandboxes' daemons over HTTP with the service's token.
type DaemonClient struct {
	HTTP  *http.Client
	Token string
	// Router, when set, is the operator's Substrate relay: addr is then an actor
	// ("<atespace>/<actor>"), and each call carries the token at RelayTokenFile.
	Router, RelayTokenFile string
}

func (d *DaemonClient) do(ctx context.Context, addr, path, contentType string, body io.Reader) (*http.Response, error) {
	return d.call(ctx, http.MethodPost, addr, path, contentType, body)
}

func (d *DaemonClient) call(ctx context.Context, method, addr, path, contentType string, body io.Reader) (*http.Response, error) {
	target := "http://" + addr + path
	if d.Router != "" {
		target = strings.TrimRight(d.Router, "/") + path
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	if d.Router != "" {
		token, err := os.ReadFile(d.RelayTokenFile)
		if err != nil {
			return nil, fmt.Errorf("reading the relay token: %w", err)
		}
		req.Header.Set(substrate.TargetActorHeader, addr)
		req.Header.Set(substrate.RelayTokenHeader, strings.TrimSpace(string(token)))
	}
	req.Header.Set("Authorization", "Bearer "+d.Token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := d.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer func() { _ = resp.Body.Close() }()
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, &DaemonError{Status: resp.StatusCode, Msg: strings.TrimSpace(string(msg))}
	}
	return resp, nil
}

// Exec implements Executor.
func (d *DaemonClient) Exec(ctx context.Context, addr string, req sandboxexec.ExecRequest) (sandboxexec.ExecResult, error) {
	raw, err := json.Marshal(req)
	if err != nil {
		return sandboxexec.ExecResult{}, err
	}
	resp, err := d.do(ctx, addr, "/exec", "application/json", bytes.NewReader(raw))
	if err != nil {
		return sandboxexec.ExecResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var res sandboxexec.ExecResult
	if err := json.NewDecoder(io.LimitReader(resp.Body, 3*sandboxexec.MaxOutput)).Decode(&res); err != nil {
		return sandboxexec.ExecResult{}, fmt.Errorf("decoding the sandbox's answer: %w", err)
	}
	return res, nil
}

// Upload implements Executor.
func (d *DaemonClient) Upload(ctx context.Context, addr, path string, body io.Reader) error {
	resp, err := d.do(ctx, addr, "/files?path="+url.QueryEscape(path), "application/octet-stream", body)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// Download opens the file at path in the sandbox; the caller closes it. A refusal (no such file,
// too large) is a *DaemonError with its status.
func (d *DaemonClient) Download(ctx context.Context, addr, path string) (io.ReadCloser, error) {
	resp, err := d.call(ctx, http.MethodGet, addr, "/files?path="+url.QueryEscape(path), "", nil)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}
