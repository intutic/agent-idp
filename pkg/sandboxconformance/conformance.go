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

// Package sandboxconformance checks a SandboxClass through a Native SandboxService on it, against
// the Sandbox Provider Contract's conformance table (docs/spec/sandbox-provider-contract.md). It
// speaks only the service's HTTP API, so it checks any class: agent-sandbox, Substrate or external.
// The sandbox image needs sh and python3.
package sandboxconformance

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// Result is one check's outcome.
type Result struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Passed bool   `json:"passed"`
	// Skipped says the check does not apply here (Detail says why); it neither passes nor fails.
	Skipped bool   `json:"skipped,omitempty"`
	Detail  string `json:"detail,omitempty"`
	Seconds int    `json:"seconds"`
}

// Report is every check's result for one class.
type Report struct {
	Class     string   `json:"class"`
	Provider  string   `json:"provider"`
	Isolation string   `json:"isolation"`
	Date      string   `json:"date"`
	Results   []Result `json:"results"`
}

// Conformant reports whether no check failed.
func (r Report) Conformant() bool {
	return !slices.ContainsFunc(r.Results, func(x Result) bool { return !x.Passed && !x.Skipped })
}

// String renders the report one check per line.
func (r Report) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Sandbox Provider Contract conformance: class %s (%s, %s)\n", r.Class, r.Provider, r.Isolation)
	for _, x := range r.Results {
		mark := "PASS"
		switch {
		case x.Skipped:
			mark = "SKIP"
		case !x.Passed:
			mark = "FAIL"
		}
		fmt.Fprintf(&b, "  %s %-14s %s", mark, x.ID, x.Title)
		if x.Detail != "" {
			fmt.Fprintf(&b, ": %s", x.Detail)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// Service is a Native SandboxService's API, reached at Base with Token.
type Service struct {
	Base  string
	Token string
	HTTP  *http.Client
}

// Options say what the checks expect of the class.
type Options struct {
	// Main is the service the checks run on (egress None); Internet, when set, one with egress
	// Internet. Its absence skips the Internet half of the egress check, with InternetSkipReason.
	Main, Internet     *Service
	InternetSkipReason string
	// Sandboxed: the class asserts its own kernel, so a sandbox's kernel release must differ from
	// every node's (NodeKernels).
	Sandboxed   bool
	NodeKernels []string
	// MaxSandboxes is Main's maxSandboxes (at least 6).
	MaxSandboxes int
	// CallerImage, when set, runs the optional images profile: a sandbox from that image.
	CallerImage string
	// StartTimeout bounds a sandbox's start; TTLTimeout how long an idle sandbox may outlive its TTL.
	StartTimeout, TTLTimeout time.Duration
	// Address answers the address other workloads reach a sandbox of Main at, as the cluster sees
	// it (a pod IP; a provider's status.address). "" falls back to the address the sandbox sees
	// itself at, which is wrong behind NAT: every masqueraded KubeVirt guest is 10.0.2.2 to itself.
	Address func(ctx context.Context, id string) (string, error)
}

type check struct {
	id, title string
	run       func(ctx context.Context, o Options) (skip string, err error)
}

var checks = []check{
	{"start", "a sandbox is ready within the timeout", checkStart},
	{"exec", "a command's exit code, stdout and stderr come back", checkExec},
	{"workdir-env", "the working directory and the request's environment apply", checkWorkdirEnv},
	{"timeout", "a command over its timeout is stopped and says so", checkTimeout},
	{"files", "a 1 MiB file goes in and comes back byte for byte", checkFiles},
	{"output-cap", "output past the cap is cut and marked truncated", checkOutputCap},
	{"kernel", "a Sandboxed class's kernel release differs from its nodes'", checkKernel},
	{"egress", "with egress None nothing outside answers; with Internet a public address does", checkEgress},
	{"metadata", "with egress Internet, no cloud metadata server answers, by name or by link-local address", checkMetadata},
	{"isolation", "two sandboxes cannot reach each other", checkIsolation},
	{"concurrency", "five sandboxes start and run at once", checkConcurrency},
	{"max-sandboxes", "one sandbox over maxSandboxes is refused with 429", checkMax},
	{"delete", "a deleted sandbox is gone", checkDelete},
	{"ttl", "an idle sandbox is gone after its TTL", checkTTL},
	{"profile:images", "a sandbox from a caller's image runs (optional)", checkImages},
}

// Run runs every check in order, each with its own sandboxes, deleting them after.
func Run(ctx context.Context, o Options) []Result {
	if o.StartTimeout == 0 {
		o.StartTimeout = 5 * time.Minute
	}
	if o.TTLTimeout == 0 {
		o.TTLTimeout = 4 * time.Minute
	}
	out := make([]Result, 0, len(checks))
	for _, c := range checks {
		start := time.Now()
		skip, err := c.run(ctx, o)
		r := Result{ID: c.id, Title: c.title, Passed: err == nil && skip == "", Skipped: skip != "", Detail: skip,
			Seconds: int(time.Since(start).Seconds())}
		if err != nil {
			r.Detail = err.Error()
		}
		out = append(out, r)
	}
	return out
}

// The service's API.

type execResult struct {
	ExitCode  int    `json:"exitCode"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated"`
}

func (s *Service) do(ctx context.Context, method, path string, body io.Reader, contentType string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(s.Base, "/")+path, body)
	if err != nil {
		return 0, nil, err
	}
	if s.Token != "" {
		req.Header.Set("Authorization", "Bearer "+s.Token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	c := s.HTTP
	if c == nil {
		c = &http.Client{Timeout: 10 * time.Minute}
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	return resp.StatusCode, out, err
}

func (s *Service) json(ctx context.Context, method, path string, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(raw)
	}
	code, raw, err := s.do(ctx, method, path, body, "application/json")
	if err != nil {
		return code, err
	}
	if code/100 != 2 {
		return code, fmt.Errorf("%s %s: %d %s", method, path, code, strings.TrimSpace(string(raw)))
	}
	if out != nil && len(raw) > 0 {
		return code, json.Unmarshal(raw, out)
	}
	return code, nil
}

// create starts a sandbox; it answers the status code too, for the limit check.
func (s *Service) create(ctx context.Context, req map[string]any) (string, int, error) {
	var out struct{ ID string }
	code, err := s.json(ctx, http.MethodPost, "/v1/sandboxes", req, &out)
	return out.ID, code, err
}

func (s *Service) remove(ctx context.Context, id string) error {
	_, err := s.json(ctx, http.MethodDelete, "/v1/sandboxes/"+id, nil, nil)
	return err
}

// exists reports whether the service still has sandbox id.
func (s *Service) exists(ctx context.Context, id string) (bool, error) {
	code, raw, err := s.do(ctx, http.MethodGet, "/v1/sandboxes/"+id, nil, "")
	switch {
	case err != nil:
		return false, err
	case code == http.StatusNotFound:
		return false, nil
	case code == http.StatusOK:
		return true, nil
	}
	return false, fmt.Errorf("GET sandbox: %d %s", code, raw)
}

func (s *Service) exec(ctx context.Context, id, command string, opts map[string]any) (execResult, error) {
	req := map[string]any{"command": command}
	maps.Copy(req, opts)
	var out execResult
	_, err := s.json(ctx, http.MethodPost, "/v1/sandboxes/"+id+"/exec", req, &out)
	return out, err
}

// ready starts a sandbox and waits until a command runs in it.
func (s *Service) ready(ctx context.Context, o Options, req map[string]any) (string, error) {
	id, _, err := s.create(ctx, req)
	if err != nil {
		return "", err
	}
	deadline := time.Now().Add(o.StartTimeout)
	for {
		res, err := s.exec(ctx, id, "true", nil)
		if err == nil && res.ExitCode == 0 {
			return id, nil
		}
		if time.Now().After(deadline) {
			_ = s.remove(context.Background(), id)
			return "", fmt.Errorf("sandbox %s did not run a command within %s: %v", id, o.StartTimeout, err)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

// with runs f on a ready sandbox of the main service and deletes it after.
func with(ctx context.Context, o Options, f func(id string) error) error {
	id, err := o.Main.ready(ctx, o, nil)
	if err != nil {
		return err
	}
	defer func() { _ = o.Main.remove(context.Background(), id) }()
	return f(id)
}

func want(cond bool, format string, a ...any) error {
	if cond {
		return nil
	}
	return fmt.Errorf(format, a...)
}

// The checks.

func checkStart(ctx context.Context, o Options) (string, error) {
	return "", with(ctx, o, func(string) error { return nil })
}

func checkExec(ctx context.Context, o Options) (string, error) {
	return "", with(ctx, o, func(id string) error {
		res, err := o.Main.exec(ctx, id, "echo out; echo err >&2; exit 3", nil)
		if err != nil {
			return err
		}
		return want(res.ExitCode == 3 && res.Stdout == "out\n" && res.Stderr == "err\n", "got exit %d stdout %q stderr %q", res.ExitCode, res.Stdout, res.Stderr)
	})
}

// home is the sandbox's $HOME, where its user may write: the working directory a Native sandbox
// starts in is its image's WORKDIR, which may be / and not writable.
func home(ctx context.Context, o Options, id string) (string, error) {
	res, err := o.Main.exec(ctx, id, `printf %s "$HOME"`, nil)
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 || !strings.HasPrefix(res.Stdout, "/") {
		return "", fmt.Errorf("the sandbox's $HOME is %q (exit %d)", res.Stdout, res.ExitCode)
	}
	return res.Stdout, nil
}

func checkWorkdirEnv(ctx context.Context, o Options) (string, error) {
	return "", with(ctx, o, func(id string) error {
		h, err := home(ctx, o, id)
		if err != nil {
			return err
		}
		if res, err := o.Main.exec(ctx, id, "mkdir -p \"$HOME/conformance/sub\"", nil); err != nil || res.ExitCode != 0 {
			return fmt.Errorf("mkdir under $HOME: %v %s", err, res.Stderr)
		}
		res, err := o.Main.exec(ctx, id, `basename "$PWD"; echo "$CONFORMANCE_VALUE"`,
			map[string]any{"cwd": h + "/conformance/sub", "env": map[string]string{"CONFORMANCE_VALUE": "a b=c"}})
		if err != nil {
			return err
		}
		return want(res.ExitCode == 0 && res.Stdout == "sub\na b=c\n", "got exit %d stdout %q stderr %q", res.ExitCode, res.Stdout, res.Stderr)
	})
}

func checkTimeout(ctx context.Context, o Options) (string, error) {
	return "", with(ctx, o, func(id string) error {
		start := time.Now()
		res, err := o.Main.exec(ctx, id, "sleep 60; echo late", map[string]any{"timeoutSeconds": 2})
		if err != nil {
			return err
		}
		took := time.Since(start)
		return want(res.ExitCode != 0 && !strings.Contains(res.Stdout, "late") && took < 30*time.Second,
			"a 2-second timeout: exit %d stdout %q after %s", res.ExitCode, res.Stdout, took.Round(time.Second))
	})
}

func checkFiles(ctx context.Context, o Options) (string, error) {
	return "", with(ctx, o, func(id string) error {
		body := make([]byte, 1<<20)
		if _, err := rand.Read(body); err != nil {
			return err
		}
		h, err := home(ctx, o, id)
		if err != nil {
			return err
		}
		path := "/v1/sandboxes/" + id + "/files?path=" + url.QueryEscape(h+"/conformance/blob.bin")
		code, raw, err := o.Main.do(ctx, http.MethodPut, path, bytes.NewReader(body), "application/octet-stream")
		if err != nil || code/100 != 2 {
			return fmt.Errorf("upload: %d %s %v", code, raw, err)
		}
		code, got, err := o.Main.do(ctx, http.MethodGet, path, nil, "")
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("download: %d %v", code, err)
		}
		return want(bytes.Equal(got, body), "the file came back as %d bytes, different from the 1048576 sent", len(got))
	})
}

func checkOutputCap(ctx context.Context, o Options) (string, error) {
	return "", with(ctx, o, func(id string) error {
		// 64 MiB is the daemon's cap (sandboxexec.MaxOutput); 65 MiB goes past it.
		res, err := o.Main.exec(ctx, id, "head -c 68157440 /dev/zero | tr '\\0' a", map[string]any{"timeoutSeconds": 300})
		if err != nil {
			return err
		}
		return want(res.Truncated && len(res.Stdout) <= 64<<20, "truncated %v with %d bytes of stdout", res.Truncated, len(res.Stdout))
	})
}

func checkKernel(ctx context.Context, o Options) (string, error) {
	if !o.Sandboxed {
		return "the class asserts HostKernel", nil
	}
	return "", with(ctx, o, func(id string) error {
		res, err := o.Main.exec(ctx, id, "uname -r", nil)
		if err != nil {
			return err
		}
		k := strings.TrimSpace(res.Stdout)
		return want(k != "" && !slices.Contains(o.NodeKernels, k), "the sandbox's kernel %q is a node's (%v)", k, o.NodeKernels)
	})
}

// connect is a command that exits 0 when host:port accepts a TCP connection within 5 seconds.
func connect(host string, port int) string {
	return fmt.Sprintf(`python3 -c "import socket; socket.create_connection(('%s', %d), 5)"`, host, port)
}

// reachesWeb is a command that exits 0 only when an HTTPS request to Google's connectivity check
// gets its 204, which only the real host answers. A TCP connect is not enough (a transparent egress
// proxy, Agent Substrate's, accepts every connection and refuses later), nor is any HTTP answer (a
// denying proxy answers 403; so does Cloudflare's site to Python's user agent). A hostname, not an
// IP: Substrate decides egress by hostname, and lets no HTTPS to a bare address out.
const reachesWeb = `python3 -c "import ssl, sys, urllib.request; ` +
	`r = urllib.request.urlopen('https://www.google.com/generate_204', timeout=10, context=ssl.create_default_context()); ` +
	`sys.exit(0 if r.status == 204 else 1)"`

func checkEgress(ctx context.Context, o Options) (string, error) {
	err := with(ctx, o, func(id string) error {
		res, err := o.Main.exec(ctx, id, reachesWeb, map[string]any{"timeoutSeconds": 30})
		if err != nil {
			return err
		}
		return want(res.ExitCode != 0, "with egress None, an HTTPS request to www.google.com was answered")
	})
	if err != nil || o.Internet == nil {
		if err == nil && o.InternetSkipReason != "" {
			return "", fmt.Errorf("egress None held; Internet not checked: %s", o.InternetSkipReason)
		}
		return "", err
	}
	id, err := o.Internet.ready(ctx, o, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = o.Internet.remove(context.Background(), id) }()
	res, err := o.Internet.exec(ctx, id, reachesWeb, map[string]any{"timeoutSeconds": 30})
	if err != nil {
		return "", err
	}
	return "", want(res.ExitCode == 0, "with egress Internet, an HTTPS request to www.google.com was not answered: %s", lastLine(res.Stderr))
}

// metadataURLs are the cloud metadata servers' instance-ID reads: GCE by name and by address, AWS
// (IMDSv1) and Azure. Internet egress must reach none of them: on a cloud node they hand out the
// node's credentials. Agent Substrate's egress gateway resolved names for an actor's "*" rule
// without filtering metadata addresses until upstream 1.0.1 (2026-11-20). A var for the tests.
var metadataURLs = []string{
	"http://metadata.google.internal/computeMetadata/v1/instance/id",
	"http://169.254.169.254/computeMetadata/v1/instance/id",
	"http://169.254.169.254/latest/meta-data/instance-id",
	"http://169.254.169.254/metadata/instance/compute/vmId?api-version=2021-02-01&format=text",
}

// reachesMetadata is a command that prints each metadata URL that answered 200 and exits 1 if any
// did. The headers are the ones each cloud requires; a refusal (403, 503) or no answer passes.
func reachesMetadata(urls []string) string {
	list, _ := json.Marshal(urls)
	return `python3 -c "import json, sys, urllib.request
hit = []
for u in json.loads(sys.argv[1]):
    r = urllib.request.Request(u, headers={'Metadata-Flavor': 'Google', 'Metadata': 'true'})
    try:
        if urllib.request.urlopen(r, timeout=5).status == 200: hit.append(u)
    except Exception:
        pass
print(' '.join(hit)); sys.exit(1 if hit else 0)" '` + string(list) + `'`
}

func checkMetadata(ctx context.Context, o Options) (string, error) {
	if o.Internet == nil {
		return "no service with egress Internet: " + o.InternetSkipReason, nil
	}
	id, err := o.Internet.ready(ctx, o, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = o.Internet.remove(context.Background(), id) }()
	res, err := o.Internet.exec(ctx, id, reachesMetadata(metadataURLs), map[string]any{"timeoutSeconds": 60})
	if err != nil {
		return "", err
	}
	return "", want(res.ExitCode == 0, "with egress Internet, a cloud metadata server answered: %s", strings.TrimSpace(res.Stdout))
}

// lastLine is the last non-empty line of s (a Python traceback's error).
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

// ownAddress is a command that prints the sandbox's own IPv4 address.
const ownAddress = `python3 -c "import socket; s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM); ` +
	`s.connect(('10.255.255.255', 1)); print(s.getsockname()[0])"`

// sandboxAddress is where other workloads reach sandbox id: Options.Address, else what it sees
// itself at.
func sandboxAddress(ctx context.Context, o Options, id string) (string, error) {
	if o.Address != nil {
		addr, err := o.Address(ctx, id)
		if err != nil || addr != "" {
			return addr, err
		}
	}
	res, err := o.Main.exec(ctx, id, ownAddress, nil)
	if err != nil || res.ExitCode != 0 {
		return "", fmt.Errorf("reading the sandbox's address: %v %s", err, res.Stderr)
	}
	return strings.TrimSpace(res.Stdout), nil
}

func checkIsolation(ctx context.Context, o Options) (string, error) {
	return "", with(ctx, o, func(a string) error {
		return with(ctx, o, func(b string) error {
			addr, err := sandboxAddress(ctx, o, a)
			if err != nil {
				return err
			}
			for _, port := range []int{9000, 22, 8080} {
				res, err := o.Main.exec(ctx, b, connect(addr, port), map[string]any{"timeoutSeconds": 30})
				if err != nil {
					return err
				}
				if res.ExitCode == 0 {
					return fmt.Errorf("the second sandbox reached the first at %s:%d", addr, port)
				}
			}
			return nil
		})
	})
}

func checkConcurrency(ctx context.Context, o Options) (string, error) {
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
		ids  []string
	)
	for i := range 5 {
		wg.Go(func() {
			id, err := o.Main.ready(ctx, o, nil)
			if err == nil {
				var res execResult
				if res, err = o.Main.exec(ctx, id, fmt.Sprintf("echo %d", i), nil); err == nil && res.Stdout != fmt.Sprintf("%d\n", i) {
					err = fmt.Errorf("sandbox %d answered %q", i, res.Stdout)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if id != "" {
				ids = append(ids, id)
			}
			if err != nil {
				errs = append(errs, err)
			}
		})
	}
	wg.Wait()
	for _, id := range ids {
		_ = o.Main.remove(context.Background(), id)
	}
	return "", errors.Join(errs...)
}

func checkMax(ctx context.Context, o Options) (string, error) {
	var ids []string
	defer func() {
		for _, id := range ids {
			_ = o.Main.remove(context.Background(), id)
		}
	}()
	for range o.MaxSandboxes {
		id, _, err := o.Main.create(ctx, nil)
		if err != nil {
			return "", fmt.Errorf("creating up to maxSandboxes (%d): %w", o.MaxSandboxes, err)
		}
		ids = append(ids, id)
	}
	id, code, err := o.Main.create(ctx, nil)
	if id != "" {
		ids = append(ids, id)
	}
	return "", want(code == http.StatusTooManyRequests, "sandbox %d of %d answered %d (%v)", o.MaxSandboxes+1, o.MaxSandboxes, code, err)
}

func checkDelete(ctx context.Context, o Options) (string, error) {
	id, err := o.Main.ready(ctx, o, nil)
	if err != nil {
		return "", err
	}
	if err := o.Main.remove(ctx, id); err != nil {
		return "", err
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		ok, err := o.Main.exists(ctx, id)
		if err != nil || !ok {
			return "", err
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("sandbox %s still answers 2 minutes after its deletion", id)
		}
		time.Sleep(3 * time.Second)
	}
}

func checkTTL(ctx context.Context, o Options) (string, error) {
	id, err := o.Main.ready(ctx, o, map[string]any{"ttlSeconds": 60})
	if err != nil {
		return "", err
	}
	deadline := time.Now().Add(time.Minute + o.TTLTimeout)
	for {
		ok, err := o.Main.exists(ctx, id)
		if err != nil || !ok {
			return "", err
		}
		if time.Now().After(deadline) {
			_ = o.Main.remove(context.Background(), id)
			return "", fmt.Errorf("a sandbox with a 60-second TTL, unused, still exists after %s", time.Minute+o.TTLTimeout)
		}
		time.Sleep(10 * time.Second)
	}
}

func checkImages(ctx context.Context, o Options) (string, error) {
	if o.CallerImage == "" {
		return "no --caller-image given", nil
	}
	id, err := o.Main.ready(ctx, o, map[string]any{"image": o.CallerImage})
	if err != nil {
		return "", err
	}
	defer func() { _ = o.Main.remove(context.Background(), id) }()
	res, err := o.Main.exec(ctx, id, "echo ok", nil)
	if err != nil {
		return "", err
	}
	return "", want(res.Stdout == "ok\n", "answered %q", res.Stdout)
}
