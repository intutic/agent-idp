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

package netpolicy

import (
	"reflect"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestAPIServerEgress(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	e, err := APIServerEgressFromEnv(env(nil))
	if err != nil || e.Mode != "cilium" || e.Port != 443 {
		t.Fatalf("default = %+v %v", e, err)
	}
	obj, err := e.Build("team", "qwen-epp-apiserver", map[string]string{"app": "epp"})
	if err != nil {
		t.Fatal(err)
	}
	u, ok := obj.(*unstructured.Unstructured)
	if !ok || u.GroupVersionKind() != CiliumNetworkPolicyGVK {
		t.Fatalf("cilium mode renders %T", obj)
	}
	egress, _, _ := unstructured.NestedSlice(u.Object, "spec", "egress")
	if !reflect.DeepEqual(egress, []any{map[string]any{"toEntities": []any{"kube-apiserver"}}}) {
		t.Errorf("egress = %v", egress)
	}

	e, err = APIServerEgressFromEnv(env(map[string]string{"API_SERVER_EGRESS_MODE": "cidr", "API_SERVER_EGRESS_CIDRS": "172.16.8.2/32, 172.16.8.3/32", "API_SERVER_EGRESS_PORT": "6443"}))
	if err != nil {
		t.Fatal(err)
	}
	obj, _ = e.Build("team", "qwen-epp-apiserver", map[string]string{"app": "epp"})
	np, ok := obj.(*networkingv1.NetworkPolicy)
	if !ok || len(np.Spec.Egress[0].To) != 2 || np.Spec.Egress[0].To[1].IPBlock.CIDR != "172.16.8.3/32" || np.Spec.Egress[0].Ports[0].Port.IntVal != 6443 {
		t.Errorf("cidr mode = %+v", obj)
	}

	for _, bad := range []map[string]string{
		{"API_SERVER_EGRESS_MODE": "cidr"},
		{"API_SERVER_EGRESS_MODE": "calico"},
		{"API_SERVER_EGRESS_PORT": "seventy"},
	} {
		if _, err := APIServerEgressFromEnv(env(bad)); err == nil {
			t.Errorf("%v must be refused", bad)
		}
	}
}
