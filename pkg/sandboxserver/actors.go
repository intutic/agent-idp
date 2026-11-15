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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/intutic/agent-idp/pkg/substrate"
	"github.com/intutic/agent-idp/pkg/substrate/ateapipb"
)

// On a Substrate SandboxClass each sandbox is an actor of the service's ActorTemplate.
const (
	templatePrefix = "sbxt-"
	// actorPort is the daemon's port in an actor: the router reaches an actor's port 80.
	actorPort = 80
	// execMount is where the exec image is mounted read-only in an actor.
	execMount = "/agentidp-bin"
	// maxSuspendAfter bounds how long an idle actor keeps running before it is suspended.
	maxSuspendAfter = 5 * time.Minute
	reapEvery       = time.Minute
	// CallTimeout bounds each call to Substrate's API: a hung ate-api must not stall the caller.
	CallTimeout = 30 * time.Second
)

// Defaults for a sandbox whose service sets no limits: Substrate requires both.
var (
	defaultActorCPU    = resource.MustParse("1")
	defaultActorMemory = resource.MustParse("1Gi")
)

// ActorTemplateInputs are what a service's ActorTemplate is built from.
type ActorTemplateInputs struct {
	Namespace, Service string
	// Image is the sandboxes' image and ExecImage the daemon's, both pinned by digest.
	Image, ExecImage string
	// Token is the service's daemon token; WorkerPool the class's WorkerPool in Namespace.
	Token, WorkerPool string
	Resources         corev1.ResourceRequirements
	// SnapshotLocation is the class's snapshot location; empty uses Substrate's default.
	SnapshotLocation string
	// Env is more environment for the sandbox (a Native caller's), on top of the daemon's own.
	Env map[string]string
	// Capabilities are added to the sandbox's (Substrate's names, no CAP_ prefix).
	Capabilities []string
	// ImageWorkdir runs commands in the image's own WORKDIR (a Native sandbox) rather than in the
	// workspace.
	ImageWorkdir bool
}

// TemplateService answers the SandboxService a template name (TemplateName) belongs to.
func TemplateService(name string) (string, bool) {
	rest, ok := strings.CutPrefix(name, templatePrefix)
	i := strings.LastIndexByte(rest, '-')
	if !ok || i <= 0 {
		return "", false
	}
	return rest[:i], true
}

// BuildActorTemplate is a service's ActorTemplate. Substrate's templates are immutable, so its
// name carries a hash of everything in it: a changed spec or token is a new template.
func BuildActorTemplate(in ActorTemplateInputs) *ateapipb.ActorTemplate {
	cpu, mem := actorLimits(in.Resources)
	execWorkdir := Workdir
	if in.ImageWorkdir {
		execWorkdir = "."
	}
	env := make([]*ateapipb.EnvVar, 0, 3+len(in.Env))
	env = append(env,
		&ateapipb.EnvVar{Name: "SANDBOX_EXEC_TOKEN", Value: in.Token},
		&ateapipb.EnvVar{Name: "SANDBOX_EXEC_PORT", Value: strconv.Itoa(actorPort)},
		&ateapipb.EnvVar{Name: "SANDBOX_EXEC_WORKDIR", Value: execWorkdir})

	sum := sha256.New()
	parts := []string{in.Image, in.ExecImage, in.Token, in.WorkerPool, cpu.String(), mem.String()}
	if in.SnapshotLocation != "" { // appended only when set, so existing templates keep their names
		parts = append(parts, in.SnapshotLocation)
	}
	for _, k := range sortedKeys(in.Env) { // likewise
		env = append(env, &ateapipb.EnvVar{Name: k, Value: in.Env[k]})
		parts = append(parts, k+"="+in.Env[k])
	}
	var sec *ateapipb.SecurityContext
	if in.ImageWorkdir { // likewise
		parts = append(parts, "workdir=image")
	}
	if len(in.Capabilities) > 0 { // likewise
		sec = &ateapipb.SecurityContext{Capabilities: &ateapipb.Capabilities{Add: in.Capabilities}}
		parts = append(parts, "caps="+strings.Join(in.Capabilities, ","))
	}
	for _, s := range parts {
		_, _ = fmt.Fprintf(sum, "%d:%s;", len(s), s)
	}
	return &ateapipb.ActorTemplate{
		Metadata: &ateapipb.ResourceMetadata{Atespace: in.Namespace,
			Name: templatePrefix + in.Service + "-" + hex.EncodeToString(sum.Sum(nil))[:10]},
		WorkerSelector: &ateapipb.Selector{MatchLabels: map[string]string{
			substrate.KagentWorkerPoolNameLabel:      in.WorkerPool,
			substrate.KagentWorkerPoolNamespaceLabel: in.Namespace,
		}},
		Containers: []*ateapipb.Container{{
			Name: ContainerName, Image: in.Image, Command: []string{execMount + "/sandbox-exec", "serve"}, Env: env,
			WakeupProbe:     &ateapipb.WakeupProbe{HttpGet: &ateapipb.HttpGetAction{Path: "/healthz", Port: actorPort}},
			VolumeMounts:    []*ateapipb.VolumeMount{{Name: "agentidp-bin", MountPath: execMount}, {Name: "workspace", MountPath: Workdir}},
			SecurityContext: sec,
		}},
		Volumes: []*ateapipb.Volume{
			{Name: "agentidp-bin", Image: &ateapipb.ImageVolumeSource{Reference: in.ExecImage}},
			{Name: "workspace", DurableDir: &ateapipb.DurableDirVolumeSource{}},
		},
		Resources: &ateapipb.ResourceRequirements{Limits: &ateapipb.Resources{CpuMillicores: cpu.MilliValue(), MemoryBytes: mem.Value()}},
		// MEMORY keeps a sandbox's processes across a suspend, as an idle sandbox did before.
		SnapshotConfig: &ateapipb.SnapshotConfig{PreferredFidelity: ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY,
			StorageLocation: in.SnapshotLocation},
	}
}

// actorLimits are a sandbox's CPU and memory: its limits, else its requests, else the defaults.
func actorLimits(r corev1.ResourceRequirements) (cpu, mem resource.Quantity) {
	pick := func(name corev1.ResourceName, def resource.Quantity) resource.Quantity {
		if q, ok := r.Limits[name]; ok {
			return q
		}
		if q, ok := r.Requests[name]; ok {
			return q
		}
		return def
	}
	return pick(corev1.ResourceCPU, defaultActorCPU), pick(corev1.ResourceMemory, defaultActorMemory)
}

// ServiceActors lists the actors in atespace made from svc's templates, those being deleted aside.
func ServiceActors(ctx context.Context, api ateapipb.ControlClient, atespace, svc string) ([]*ateapipb.Actor, error) {
	ctx, cancel := context.WithTimeout(ctx, CallTimeout)
	defer cancel()
	var out []*ateapipb.Actor
	token := ""
	for {
		resp, err := api.ListActors(ctx, &ateapipb.ListActorsRequest{Atespace: atespace, Options: &ateapipb.ListOptions{PageToken: token}})
		if err != nil {
			return nil, err
		}
		for _, a := range resp.GetActors() {
			if a.GetStatus().GetState() == ateapipb.ActorState_ACTOR_STATE_DELETING {
				continue
			}
			if owner, ok := TemplateService(a.GetActorTemplate().GetName()); ok && owner == svc {
				out = append(out, a)
			}
		}
		if token = resp.GetNextPageToken(); token == "" {
			return out, nil
		}
	}
}

// ActorSandboxes keeps a service's sandboxes as Substrate actors: a command makes or resumes one
// (the router resumes a suspended actor on its first request), an idle one is suspended, and one
// idle past IdleTTL is deleted. Substrate suspends nothing by itself.
type ActorSandboxes struct {
	API ateapipb.ControlClient
	// Atespace is the service's namespace's; Template the service's current ActorTemplate.
	Atespace, Service, Template, Tenant string
	MaxSandboxes                        int
	IdleTTL                             time.Duration
	Log                                 *slog.Logger
	Clock                               func() time.Time
	// Native, for a Native service, is what its per-image templates are built from (Image and Env
	// filled per sandbox) and the egress each sandbox gets.
	Native *NativeActors

	mu      sync.Mutex
	used    map[string]time.Time // actor → when its last command ended or started
	busy    map[string]int       // actor → commands in flight: never suspended under one
	reaping map[string]bool      // actor → being suspended or deleted: a command waits
	create  sync.Mutex           // serializes the limit check with a create
}

func (a *ActorSandboxes) now() time.Time {
	if a.Clock != nil {
		return a.Clock()
	}
	return time.Now()
}

// Acquire answers the actor ("<atespace>/<actor>") a command for sandbox id runs in, making it
// if it does not exist. Release must follow when the command ends.
func (a *ActorSandboxes) Acquire(ctx context.Context, name, id string) (string, error) {
	if err := a.mark(ctx, name, 1); err != nil {
		return "", err
	}
	callCtx, cancel := context.WithTimeout(ctx, CallTimeout)
	defer cancel()
	got, err := a.API.GetActor(callCtx, &ateapipb.GetActorRequest{Actor: &ateapipb.ObjectRef{Atespace: a.Atespace, Name: name}})
	switch {
	case status.Code(err) == codes.NotFound:
		err = a.createActor(callCtx, name, id)
	case err != nil:
	case got.GetStatus().GetState() == ateapipb.ActorState_ACTOR_STATE_DELETING:
		err = &httpError{http.StatusServiceUnavailable, "the sandbox is being deleted after idling: retry to start a new one"}
	default:
		if owner, ok := TemplateService(got.GetActorTemplate().GetName()); !ok || owner != a.Service {
			err = &httpError{http.StatusForbidden, "Sandbox does not belong to tenant " + a.Tenant}
		}
	}
	if err != nil {
		a.Release(name)
		return "", err
	}
	return a.Atespace + "/" + name, nil
}

// Release ends a command Acquire started.
func (a *ActorSandboxes) Release(name string) { _ = a.mark(context.Background(), name, -1) }

// mark counts a command starting (delta 1, after any suspend or delete of the actor in progress)
// or ending (-1).
func (a *ActorSandboxes) mark(ctx context.Context, name string, delta int) error {
	for {
		a.mu.Lock()
		a.init()
		if delta < 0 || !a.reaping[name] {
			a.used[name] = a.now()
			if a.busy[name] += delta; a.busy[name] <= 0 {
				delete(a.busy, name)
			}
			a.mu.Unlock()
			return nil
		}
		a.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (a *ActorSandboxes) init() {
	if a.used == nil {
		a.used, a.busy, a.reaping = map[string]time.Time{}, map[string]int{}, map[string]bool{}
	}
}

func (a *ActorSandboxes) createActor(ctx context.Context, name, id string) error {
	return a.createActorFrom(ctx, name, id, a.Template)
}

func (a *ActorSandboxes) createActorFrom(ctx context.Context, name, id, template string) error {
	a.create.Lock()
	defer a.create.Unlock()
	actors, err := ServiceActors(ctx, a.API, a.Atespace, a.Service)
	if err != nil {
		return err
	}
	// An actor being deleted no longer holds a slot: a trial that ends frees its sandbox for the next.
	actors = slices.DeleteFunc(actors, func(act *ateapipb.Actor) bool {
		return act.GetStatus().GetState() == ateapipb.ActorState_ACTOR_STATE_DELETING
	})
	if len(actors) >= a.MaxSandboxes {
		return &httpError{http.StatusTooManyRequests, fmt.Sprintf("this sandbox service runs at most %d sandboxes", a.MaxSandboxes)}
	}
	_, err = a.API.CreateActor(ctx, &ateapipb.CreateActorRequest{Actor: &ateapipb.Actor{
		Metadata:      &ateapipb.ResourceMetadata{Atespace: a.Atespace, Name: name},
		ActorTemplate: &ateapipb.ObjectRef{Atespace: a.Atespace, Name: template},
	}})
	if status.Code(err) == codes.AlreadyExists {
		return nil
	}
	if err == nil {
		a.Log.Info("sandbox created", "sandbox", id, "actor", name)
	}
	return err
}

// Start reaps idle actors every minute until ctx ends.
func (a *ActorSandboxes) Start(ctx context.Context) error {
	t := time.NewTicker(reapEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			if err := a.Reap(ctx); err != nil {
				a.Log.Warn("reaping idle sandboxes", "err", err)
			}
		}
	}
}

// Reap suspends actors idle past a quarter of IdleTTL (at most 5m) and deletes those idle past
// IdleTTL. An actor this process has not seen (after a restart) counts as used now: deleting late
// beats losing a sandbox's state early.
func (a *ActorSandboxes) Reap(ctx context.Context) error {
	actors, err := ServiceActors(ctx, a.API, a.Atespace, a.Service)
	if err != nil {
		return err
	}
	now := a.now()
	for _, act := range actors {
		name, state := act.GetMetadata().GetName(), act.GetStatus().GetState()
		a.mu.Lock()
		a.init()
		last, seen := a.used[name]
		if !seen {
			last = now
			a.used[name] = last
		}
		del := now.Sub(last) >= a.ttlOf(name)
		suspend := !del && state == ateapipb.ActorState_ACTOR_STATE_RUNNING && now.Sub(last) >= min(a.ttlOf(name)/4, maxSuspendAfter)
		if a.busy[name] > 0 || (!del && !suspend) {
			a.mu.Unlock()
			continue
		}
		a.reaping[name] = true // a command for it waits until this is done
		a.mu.Unlock()
		a.reap(ctx, name, del)
		a.mu.Lock()
		delete(a.reaping, name)
		if del {
			delete(a.used, name)
		}
		a.mu.Unlock()
	}
	return nil
}

// reap deletes (del) or suspends actor name.
func (a *ActorSandboxes) reap(ctx context.Context, name string, del bool) {
	ctx, cancel := context.WithTimeout(ctx, CallTimeout)
	defer cancel()
	ref := &ateapipb.ObjectRef{Atespace: a.Atespace, Name: name}
	if del {
		if _, err := a.API.DeleteActor(ctx, &ateapipb.DeleteActorRequest{Actor: ref}); err != nil && status.Code(err) != codes.NotFound {
			a.Log.Warn("deleting an idle sandbox", "actor", name, "err", err)
			return
		}
		a.Log.Info("sandbox deleted after idling", "actor", name)
		return
	}
	if _, err := a.API.SuspendActor(ctx, &ateapipb.SuspendActorRequest{Actor: ref}); err != nil {
		a.Log.Warn("suspending an idle sandbox", "actor", name, "err", err)
	}
}
