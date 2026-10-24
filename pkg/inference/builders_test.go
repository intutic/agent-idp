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

package inference

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var pool = Pool{Namespace: "team", Name: "qwen", PodLabels: map[string]string{"platform.agentidp.io/model-pool": "qwen"},
	TargetPort: 8000, Image: "ghcr.io/llm-d/llm-d-router-endpoint-picker:v1.0.0"}

func TestBuildInferencePool(t *testing.T) {
	u, err := BuildInferencePool(pool)
	if err != nil {
		t.Fatal(err)
	}
	if u.GroupVersionKind() != InferencePoolGVK || u.GetName() != "qwen" || u.GetNamespace() != "team" {
		t.Errorf("identity = %s %s/%s", u.GroupVersionKind(), u.GetNamespace(), u.GetName())
	}
	spec, _, _ := unstructured.NestedMap(u.Object, "spec")
	want := map[string]any{
		"selector":    map[string]any{"matchLabels": map[string]any{"platform.agentidp.io/model-pool": "qwen"}},
		"targetPorts": []any{map[string]any{"number": int64(8000)}},
		"appProtocol": "http",
		"endpointPickerRef": map[string]any{"name": "qwen-epp", "port": map[string]any{"number": int64(9002)},
			"failureMode": "FailOpen"},
	}
	if !reflect.DeepEqual(spec, want) {
		t.Errorf("spec = %v\nwant %v", spec, want)
	}
	closed := pool
	closed.FailureMode = "FailClose"
	u, _ = BuildInferencePool(closed)
	if mode, _, _ := unstructured.NestedString(u.Object, "spec", "endpointPickerRef", "failureMode"); mode != "FailClose" {
		t.Errorf("failureMode = %q", mode)
	}
}

func TestBuildEPP(t *testing.T) {
	cm, sa, role, binding, svc, dep := BuildEPP(pool)
	for _, n := range []string{cm.Name, sa.Name, role.Name, binding.Name, svc.Name, dep.Name} {
		if n != "qwen-epp" {
			t.Errorf("name %q, want qwen-epp for every picker object", n)
		}
	}
	if binding.Subjects[0].Namespace != "team" || binding.Subjects[0].Name != "qwen-epp" || binding.RoleRef.Name != "qwen-epp" {
		t.Errorf("binding = %+v: it binds the pool's own picker, in the pool's namespace", binding)
	}
	var resources []string
	for _, r := range role.Rules {
		resources = append(resources, r.Resources...)
		if !slices.Equal(r.Verbs, []string{"get", "list", "watch"}) {
			t.Errorf("rule %v grants %v: the picker only reads", r.Resources, r.Verbs)
		}
	}
	if !slices.Contains(resources, "pods") || !slices.Contains(resources, "inferencepools") {
		t.Errorf("resources = %v", resources)
	}
	c := dep.Spec.Template.Spec.Containers[0]
	args := c.Args
	for flag, want := range map[string]string{"--pool-name": "qwen", "--pool-namespace": "team", "--pool-group": Group, "--config-file": "/config/plugins.yaml"} {
		i := slices.Index(args, flag)
		if i < 0 || args[i+1] != want {
			t.Errorf("%s = %v, want %s", flag, args, want)
		}
	}
	if !slices.Contains(args, "--metrics-endpoint-auth=false") {
		t.Errorf("args = %v: the picker cannot review tokens, so its metrics are network-scoped instead", args)
	}
	if c.Image != pool.Image || *dep.Spec.Replicas != 1 || dep.Spec.Strategy.Type != "Recreate" {
		t.Errorf("deployment = %s %d %s", c.Image, *dep.Spec.Replicas, dep.Spec.Strategy.Type)
	}
	if c.Resources.Requests.Cpu().String() != "100m" {
		t.Errorf("cpu request = %s: the default is small, not llm-d's 8 CPU", c.Resources.Requests.Cpu())
	}
	if c.ReadinessProbe.GRPC.Port != EPPHealthPort || *c.ReadinessProbe.GRPC.Service != "readiness" ||
		*c.LivenessProbe.GRPC.Service != "liveness" {
		t.Errorf("probes = %+v / %+v", c.ReadinessProbe, c.LivenessProbe)
	}
	if !strings.HasPrefix(cm.Data["plugins.yaml"], "apiVersion: llm-d.ai/v1\n") {
		t.Errorf("plugin config is not llm-d.ai/v1: %q", cm.Data["plugins.yaml"][:40])
	}
	if svc.Spec.Ports[0].Port != EPPGRPCPort || *svc.Spec.Ports[0].AppProtocol != "kubernetes.io/h2c" {
		t.Errorf("service ports = %+v", svc.Spec.Ports)
	}
	if dep.Spec.Template.Labels[LabelEndpointPicker] != "qwen" {
		t.Errorf("pod labels = %v: the gateway's egress policy selects pickers by this label", dep.Spec.Template.Labels)
	}
}

func TestBuildEPPNetworkPolicy(t *testing.T) {
	np := BuildEPPNetworkPolicy(pool, "agentidp-system", map[string]string{"gateway.networking.k8s.io/gateway-name": "agentidp-gateway"})
	in := np.Spec.Ingress[0]
	if in.Ports[0].Port.IntVal != EPPGRPCPort || in.From[0].PodSelector.MatchLabels["gateway.networking.k8s.io/gateway-name"] != "agentidp-gateway" {
		t.Errorf("ingress = %+v: only the gateway proxy asks the picker", in)
	}
	if len(np.Spec.Egress) != 2 || np.Spec.Egress[1].Ports[0].Port.IntVal != 8000 ||
		!reflect.DeepEqual(np.Spec.Egress[1].To[0].PodSelector.MatchLabels, pool.PodLabels) {
		t.Errorf("egress = %+v: DNS, and the pool's replicas' metrics on the serving port", np.Spec.Egress)
	}
}

func TestBuildRoute(t *testing.T) {
	route, err := BuildRoute("agentidp-gateway", "agentidp-system", "team", "qwen", nil)
	if err != nil {
		t.Fatal(err)
	}
	rules, _, _ := unstructured.NestedSlice(route.Object, "spec", "rules")
	rule := rules[0].(map[string]any)
	if got := rule["matches"].([]any)[0].(map[string]any)["path"].(map[string]any)["value"]; got != "/models/team/qwen/" {
		t.Errorf("path = %v", got)
	}
	if got := rule["backendRefs"]; !reflect.DeepEqual(got, []any{map[string]any{"group": Group, "kind": "InferencePool", "name": "qwen", "weight": int64(100)}}) {
		t.Errorf("backendRefs = %v", got)
	}
	parents, _, _ := unstructured.NestedSlice(route.Object, "spec", "parentRefs")
	if parents[0].(map[string]any)["namespace"] != "agentidp-system" {
		t.Errorf("parentRefs = %v", parents)
	}

	route, _ = BuildRoute("agentidp-gateway", "agentidp-system", "team", "qwen", &Canary{Name: "qwen-next", WeightPercent: 10})
	rules, _, _ = unstructured.NestedSlice(route.Object, "spec", "rules")
	backends := rules[0].(map[string]any)["backendRefs"].([]any)
	if len(backends) != 2 || backends[0].(map[string]any)["weight"] != int64(90) || backends[1].(map[string]any)["name"] != "qwen-next" ||
		backends[1].(map[string]any)["weight"] != int64(10) {
		t.Errorf("canary backendRefs = %v", backends)
	}
	if _, err := BuildRoute("", "agentidp-system", "team", "qwen", nil); err == nil {
		t.Error("a route without a Gateway must be an error")
	}
	want := "http://agentidp-gateway.agentidp-system.svc.cluster.local/models/team/qwen/v1"
	if got := Endpoint("agentidp-gateway", "agentidp-system", "team", "qwen"); got != want {
		t.Errorf("Endpoint = %s", got)
	}
}

func TestBuildAuthPolicy(t *testing.T) {
	u, err := BuildAuthPolicy("team", "qwen")
	if err != nil {
		t.Fatal(err)
	}
	targets, _, _ := unstructured.NestedSlice(u.Object, "spec", "targetRefs")
	if targets[0].(map[string]any)["name"] != "qwen-model-route" {
		t.Errorf("targetRefs = %v", targets)
	}
	auth, _, _ := unstructured.NestedMap(u.Object, "spec", "traffic", "apiKeyAuthentication")
	if auth["mode"] != "Strict" || !reflect.DeepEqual(auth["secretRef"], map[string]any{"name": "qwen-model-route-key"}) {
		t.Errorf("apiKeyAuthentication = %v", auth)
	}
}

func TestPoolAccepted(t *testing.T) {
	status := func(conds ...map[string]any) *unstructured.Unstructured {
		c := make([]any, len(conds))
		for i := range conds {
			c[i] = conds[i]
		}
		return &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"parents": []any{map[string]any{"conditions": c}}}}}
	}
	if ok, _ := PoolAccepted(&unstructured.Unstructured{Object: map[string]any{}}); ok {
		t.Error("no parents is not accepted")
	}
	if ok, msg := PoolAccepted(status(map[string]any{"type": "Accepted", "status": "True"})); ok || msg == "" {
		t.Errorf("ResolvedRefs missing = %v %q", ok, msg)
	}
	if ok, _ := PoolAccepted(status(map[string]any{"type": "Accepted", "status": "True"}, map[string]any{"type": "ResolvedRefs", "status": "True"})); !ok {
		t.Error("both True is accepted")
	}
}

func TestBuildEPP_DisaggregatedProfile(t *testing.T) {
	p := Pool{Namespace: "team-a", Name: "qwen", PodLabels: map[string]string{"platform.agentidp.io/model-pool": "qwen"}, TargetPort: 8000, Image: "epp"}
	cm, _, _, _, _, _ := BuildEPP(p)
	if strings.Contains(cm.Data["plugins.yaml"], "prefill-filter") {
		t.Error("a pool that is not disaggregated gets the default profile")
	}
	p.Disaggregated = true
	cm, _, _, _, _, _ = BuildEPP(p)
	for _, want := range []string{"disagg-profile-handler", "prefill-filter", "decode-filter", "name: prefill", "name: decode", "metrics-data-source"} {
		if !strings.Contains(cm.Data["plugins.yaml"], want) {
			t.Errorf("the P/D profile lacks %q", want)
		}
	}
}
