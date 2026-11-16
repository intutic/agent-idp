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
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/intutic/agent-idp/pkg/substrate/ateapipb"
)

// A Native service on an Agent Substrate class keeps each sandbox as an actor of its own, from an
// ActorTemplate per image (and env): Substrate's templates are immutable and name one image, so
// the server makes one for each image a caller asks for, from the inputs the operator gave the
// service's own template. The operator prunes a template no actor uses; one pruned between its
// creation here and the actor's is made again.

// NativeActors are what a Native service's actors are made from.
type NativeActors struct {
	// Inputs are the service's template inputs; Image and Env are set per sandbox.
	Inputs ActorTemplateInputs
	// Egress is each sandbox's egress policy (native.egress Internet, native.gateway); none
	// leaves Substrate's default.
	Egress []*ateapipb.EgressRule
}

// NativeActorsConfig is how the operator tells a Native server on Agent Substrate to build its
// actors (SANDBOX_SUBSTRATE_NATIVE, JSON): the service template's inputs other than the image, the
// token (the server's own) and the namespace and service.
type NativeActorsConfig struct {
	ExecImage        string `json:"execImage"`
	WorkerPool       string `json:"workerPool"`
	SnapshotLocation string `json:"snapshotLocation,omitempty"`
	CPU              string `json:"cpu,omitempty"`
	Memory           string `json:"memory,omitempty"`
	// RunAs is the user commands run as (native.user NonRoot); empty runs the image's user.
	RunAs       string `json:"runAs,omitempty"`
	Internet    bool   `json:"internet,omitempty"`
	GatewayHost string `json:"gatewayHost,omitempty"`
}

// Actors is c as NativeActors for service svc in namespace ns, whose daemons take token.
func (c NativeActorsConfig) Actors(ns, svc, token string) (*NativeActors, error) {
	res := corev1.ResourceRequirements{Limits: corev1.ResourceList{}}
	for name, v := range map[corev1.ResourceName]string{corev1.ResourceCPU: c.CPU, corev1.ResourceMemory: c.Memory} {
		if v == "" {
			continue
		}
		q, err := resource.ParseQuantity(v)
		if err != nil {
			return nil, fmt.Errorf("%s %q: %w", name, v, err)
		}
		res.Limits[name] = q
	}
	// An actor runs its image's user without the runtime's default capabilities. NonRoot: the
	// daemon (root in most task images) needs CHOWN, SETUID and SETGID to hand the workspace to the
	// sandbox user and drop to it, and DAC_OVERRIDE and FOWNER to write uploads into directories it
	// has handed over (without them a file uploaded under $HOME is "permission denied"; found by the
	// conformance suite, 2026-11-15). Commands run as the sandbox user, whose exec clears all of them.
	// Root: the runtime's default set, as a Root pod sandbox has, which package managers need
	// (Substrate accepts all of it but MKNOD and NET_RAW).
	var env map[string]string
	caps := rootCapabilities
	if c.RunAs != "" {
		env = map[string]string{"SANDBOX_EXEC_RUN_AS": c.RunAs}
		caps = []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "SETGID", "SETUID"}
	}
	return &NativeActors{
		Inputs: ActorTemplateInputs{Namespace: ns, Service: svc, ExecImage: c.ExecImage, Token: token, WorkerPool: c.WorkerPool,
			Resources: res, SnapshotLocation: c.SnapshotLocation, Env: env, Capabilities: caps, ImageWorkdir: true},
		Egress: NativeEgress(c.Internet, c.GatewayHost),
	}, nil
}

// rootCapabilities are the container runtime's default capabilities that Substrate grants on
// request.
var rootCapabilities = []string{"AUDIT_WRITE", "CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL",
	"NET_BIND_SERVICE", "SETFCAP", "SETGID", "SETPCAP", "SETUID", "SYS_CHROOT"}

// nativeActorPrefix starts a Native sandbox's actor name; the sandbox's TTL in seconds ends it
// ("nsb-<uuid>-<seconds>"), so a restarted server still knows it.
const nativeActorPrefix = "nsb-"

// NativeActorName is sandbox id's actor, keeping ttl.
func NativeActorName(id string, ttl time.Duration) string {
	return fmt.Sprintf("%s%s-%d", nativeActorPrefix, id, int(ttl.Seconds()))
}

// ttlOf is an actor's idle TTL: a Native sandbox's own, else the service's.
func (a *ActorSandboxes) ttlOf(name string) time.Duration {
	if rest, ok := strings.CutPrefix(name, nativeActorPrefix); ok {
		if i := strings.LastIndexByte(rest, '-'); i > 0 {
			if secs, err := strconv.Atoi(rest[i+1:]); err == nil && secs > 0 {
				return time.Duration(secs) * time.Second
			}
		}
	}
	return a.IdleTTL
}

// CreateNative makes sandbox id's actor from image, with env, and gives it the service's egress.
func (a *ActorSandboxes) CreateNative(ctx context.Context, id, image string, env map[string]string, ttl time.Duration) error {
	in := a.Native.Inputs
	in.Image, in.Env = image, mergeEnv(in.Env, env)
	tmpl := BuildActorTemplate(in)
	name := NativeActorName(id, ttl)
	ctx, cancel := context.WithTimeout(ctx, 3*CallTimeout)
	defer cancel()
	if tmpl.GetSnapshotConfig().GetStorageLocation() != "" {
		// Substrate refuses a per-template location unless the caller allows preview fields.
		ctx = metadata.AppendToOutgoingContext(ctx, "ate-preview-allowed", "true")
	}
	if err := a.mark(ctx, name, 1); err != nil {
		return err
	}
	released := false
	release := func() {
		if !released {
			released = true
			a.Release(name)
		}
	}
	defer release()
	var err error
	for range 2 {
		if _, err = a.API.CreateActorTemplate(ctx, &ateapipb.CreateActorTemplateRequest{ActorTemplate: tmpl}); err != nil && status.Code(err) != codes.AlreadyExists {
			if status.Code(err) == codes.InvalidArgument {
				return &httpError{http.StatusBadRequest, "Agent Substrate refused a template for image " + image + ": " + status.Convert(err).Message()}
			}
			return fmt.Errorf("creating the ActorTemplate for image %s: %w", image, err)
		}
		// NotFound: the operator pruned the template in between; make it again.
		if err = a.createActorFrom(ctx, name, id, tmpl.GetMetadata().GetName()); status.Code(err) != codes.NotFound {
			break
		}
	}
	if err != nil {
		return err
	}
	if len(a.Native.Egress) == 0 {
		return nil
	}
	_, err = a.API.CreateActorEgressPolicy(ctx, &ateapipb.CreateActorEgressPolicyRequest{
		Actor: &ateapipb.ObjectRef{Atespace: a.Atespace, Name: name},
		EgressPolicy: &ateapipb.EgressPolicy{Metadata: &ateapipb.ResourceMetadata{Atespace: a.Atespace, Name: "default"},
			Rules: a.Native.Egress},
	})
	if err != nil && status.Code(err) != codes.AlreadyExists {
		// A sandbox without its egress is not the one asked for. Delete waits until no call uses the
		// actor, and this one does until released: release it first, or Delete waits on itself. It
		// runs past the request's cancel, but not forever.
		release()
		del, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*CallTimeout)
		a.Delete(del, name)
		cancel()
		if status.Code(err) == codes.InvalidArgument {
			return fmt.Errorf("agent Substrate refused the sandbox's egress policy: %s", status.Convert(err).Message())
		}
		return fmt.Errorf("setting the sandbox's egress: %w", err)
	}
	return nil
}

func mergeEnv(base, extra map[string]string) map[string]string {
	if len(extra) == 0 {
		return base
	}
	out := make(map[string]string, len(base)+len(extra))
	maps.Copy(out, base)
	maps.Copy(out, extra)
	return out
}

// NativeActor is sandbox id's actor, or 404.
func (a *ActorSandboxes) NativeActor(ctx context.Context, id string) (*ateapipb.Actor, error) {
	ctx, cancel := context.WithTimeout(ctx, CallTimeout)
	defer cancel()
	actors, err := ServiceActors(ctx, a.API, a.Atespace, a.Service)
	if err != nil {
		return nil, err
	}
	for _, act := range actors {
		if strings.HasPrefix(act.GetMetadata().GetName(), nativeActorPrefix+id+"-") &&
			act.GetStatus().GetState() != ateapipb.ActorState_ACTOR_STATE_DELETING {
			return act, nil
		}
	}
	return nil, &httpError{http.StatusNotFound, "no sandbox " + id}
}

// Use answers where actor name is reached, for a call; Release must follow. Unlike Acquire it
// never makes the actor.
func (a *ActorSandboxes) Use(ctx context.Context, name string) (string, error) {
	if err := a.mark(ctx, name, 1); err != nil {
		return "", err
	}
	callCtx, cancel := context.WithTimeout(ctx, CallTimeout)
	defer cancel()
	got, err := a.API.GetActor(callCtx, &ateapipb.GetActorRequest{Actor: &ateapipb.ObjectRef{Atespace: a.Atespace, Name: name}})
	switch {
	case status.Code(err) == codes.NotFound, err == nil && got.GetStatus().GetState() == ateapipb.ActorState_ACTOR_STATE_DELETING:
		err = &httpError{http.StatusNotFound, "the sandbox was deleted"}
	case err == nil:
		return a.Atespace + "/" + name, nil
	}
	a.Release(name)
	return "", err
}

// Delete deletes actor name now, after commands in flight on it.
func (a *ActorSandboxes) Delete(ctx context.Context, name string) {
	for {
		a.mu.Lock()
		a.init()
		if a.busy[name] == 0 && !a.reaping[name] {
			a.reaping[name] = true
			a.mu.Unlock()
			break
		}
		a.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
	a.reap(ctx, name, true)
	a.mu.Lock()
	delete(a.reaping, name)
	delete(a.used, name)
	a.mu.Unlock()
}

// TemplateImage is the sandbox image of template name.
func (a *ActorSandboxes) TemplateImage(ctx context.Context, name string) string {
	ctx, cancel := context.WithTimeout(ctx, CallTimeout)
	defer cancel()
	t, err := a.API.GetActorTemplate(ctx, &ateapipb.GetActorTemplateRequest{ActorTemplate: &ateapipb.ObjectRef{Atespace: a.Atespace, Name: name}})
	if err != nil || len(t.GetContainers()) == 0 {
		return ""
	}
	return t.GetContainers()[0].GetImage()
}

// NativeEgress is a Native service's egress on Substrate: every name over HTTP and TLS for
// Internet, and the gateway's name over HTTP for the gateway. Substrate's egress is by hostname:
// a connection to a bare IP address matches no rule.
func NativeEgress(internet bool, gatewayHost string) []*ateapipb.EgressRule {
	var rules []*ateapipb.EgressRule
	all := &ateapipb.Ports{All: &ateapipb.AllPorts{}}
	if internet {
		// HTTP to any host on any port, and TLS passed through untouched on 443, so the sandbox's own
		// certificate checks hold (an http rule would have Substrate's egress terminate TLS). Not both
		// on all ports: Substrate refuses two "*" rules that tie on every port. A rule naming its port
		// wins over one on all ports, so 443 is TLS. Substrate decides by hostname (the SNI): HTTPS to a
		// bare IP address, or on a port other than 443, is not let out.
		rules = append(rules,
			&ateapipb.EgressRule{Http: &ateapipb.HttpRule{Hostnames: []string{"*"}, Ports: all}},
			&ateapipb.EgressRule{TlsPassthrough: &ateapipb.TlsPassthroughRule{Hostnames: []string{"*"},
				Ports: &ateapipb.Ports{Numbers: []int32{443}}}})
	}
	if gatewayHost != "" {
		rules = append(rules, &ateapipb.EgressRule{Http: &ateapipb.HttpRule{Hostnames: []string{gatewayHost},
			Ports: &ateapipb.Ports{Numbers: []int32{80}}}})
	}
	return rules
}
