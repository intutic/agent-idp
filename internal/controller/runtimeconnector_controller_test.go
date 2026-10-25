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

package controller

import (
	"context"
	"encoding/json"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/connector"
	"github.com/intutic/agent-idp/pkg/netpolicy"
)

var _ = Describe("RuntimeConnectorReconciler", func() {
	var (
		ns string
		r  *RuntimeConnectorReconciler
		rc *platformv1beta1.RuntimeConnector
	)

	reconcileOnce := func() {
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rc)})
		Expect(err).NotTo(HaveOccurred())
	}
	ready := func() *metav1.Condition {
		live := &platformv1beta1.RuntimeConnector{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rc), live)).To(Succeed())
		for i := range live.Status.Conditions {
			if live.Status.Conditions[i].Type == "Ready" {
				return &live.Status.Conditions[i]
			}
		}
		return nil
	}
	newAgent := func(name, endpoint string) {
		ma := &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: platformv1beta1.ManagedAgentSpec{
				Purpose: "Works Multica issues",
				Harness: platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeDeclarative},
				Model:   platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendExternalAPI, Provider: "anthropic", Model: "claude-sonnet"},
			},
		}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		if endpoint != "" {
			ma.Status.Endpoint = endpoint
			Expect(k8sClient.Status().Update(ctx, ma)).To(Succeed())
		}
	}
	deployment := func() *appsv1.Deployment {
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: connector.Name(rc.Name)}, dep)).To(Succeed())
		return dep
	}

	BeforeEach(func() {
		ns = "connector-" + randSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		r = &RuntimeConnectorReconciler{
			Client: k8sClient, Applier: NewApplier(k8sClient, k8sClient.Scheme()), Image: "ghcr.io/intutic/connector:test",
			GatewayName: "agentidp-gateway", GatewayNamespace: "agentidp-system",
			APIServerEgress: netpolicy.APIServerEgress{Mode: "cidr", CIDRs: []string{"172.18.0.2/32"}, Port: 6443},
		}
		rc = &platformv1beta1.RuntimeConnector{
			ObjectMeta: metav1.ObjectMeta{Name: "board", Namespace: ns},
			Spec: platformv1beta1.RuntimeConnectorSpec{
				Type: platformv1beta1.RuntimeConnectorMultica, Endpoint: "https://multica.example.com", WorkspaceID: "ws-1",
				CredentialsSecretRef: "multica-token",
				Runtimes:             []platformv1beta1.ConnectorRuntime{{Name: "Agent-IDP coder", AgentRef: "coder"}},
			},
		}
		Expect(k8sClient.Create(ctx, rc)).To(Succeed())
	})

	It("waits for its agent and its credential, saying which", func() {
		reconcileOnce()
		Expect(ready().Reason).To(Equal(reasonConnectorAgentNotFound))

		newAgent("coder", "")
		reconcileOnce()
		Expect(ready().Reason).To(Equal(reasonConnectorAgentNotReady))

		withEndpoint(ns, "coder")
		reconcileOnce()
		Expect(ready().Reason).To(Equal(reasonConnectorNoCredentials))
		Expect(ready().Status).To(Equal(metav1.ConditionFalse))
	})

	It("renders the connector, its identity and its network reach, and reports Running once available", func() {
		newAgent("coder", "http://agentidp-gateway.agentidp-system.svc.cluster.local/a2a/"+ns+"/coder/")
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "multica-token", Namespace: ns},
			Data: map[string][]byte{platformv1beta1.RuntimeConnectorCredentialKey: []byte("mul_x")}}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		reconcileOnce()
		Expect(ready().Reason).To(Equal(reasonConnectorStarting))

		dep := deployment()
		Expect(*dep.Spec.Replicas).To(Equal(int32(1)), "spec.replicas defaults to one")
		Expect(dep.Spec.Strategy.Type).NotTo(Equal(appsv1.RecreateDeploymentStrategyType), "replicas share the daemon id, so they roll")
		pod := dep.Spec.Template.Spec
		Expect(pod.ServiceAccountName).To(Equal("board-connector"))
		c := pod.Containers[0]
		Expect(c.Image).To(Equal("ghcr.io/intutic/connector:test"))
		env := map[string]corev1.EnvVar{}
		for _, e := range c.Env {
			env[e.Name] = e
		}
		// The credential comes from the Secret, never as a literal.
		Expect(env["CONNECTOR_TOKEN"].Value).To(BeEmpty())
		Expect(env["CONNECTOR_TOKEN"].ValueFrom.SecretKeyRef.Name).To(Equal("multica-token"))
		var cfg map[string]any
		Expect(json.Unmarshal([]byte(env["CONNECTOR_CONFIG"].Value), &cfg)).To(Succeed())
		Expect(cfg["daemonID"]).To(Equal(string(liveConnector(rc).UID)))
		Expect(cfg["concurrency"]).To(Equal(float64(4)))
		rt := cfg["runtimes"].([]any)[0].(map[string]any)
		Expect(rt).To(Equal(map[string]any{"name": "Agent-IDP coder", "agent": "coder", "model": "claude-sonnet",
			"endpoint": "http://agentidp-gateway.agentidp-system.svc.cluster.local/a2a/" + ns + "/coder/"}))
		Expect(pod.Volumes[0].Projected.Sources[0].ServiceAccountToken.Audience).To(Equal("agentidp-gateway"))
		Expect(*c.SecurityContext.ReadOnlyRootFilesystem).To(BeTrue())

		role := &rbacv1.Role{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "board-connector"}, role)).To(Succeed())
		Expect(role.Rules).To(HaveLen(2))
		Expect(role.Rules[1].ResourceNames).To(Equal([]string{"board"}))

		np := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "board-connector"}, np)).To(Succeed())
		Expect(np.Spec.Egress).To(HaveLen(3))
		Expect(np.Spec.Egress[1].To[0].PodSelector.MatchLabels).To(HaveKeyWithValue("gateway.networking.k8s.io/gateway-name", "agentidp-gateway"))
		Expect(np.Spec.Egress[2].Ports[0].Port.IntValue()).To(Equal(443))
		api := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "board-connector-apiserver"}, api)).To(Succeed())

		// envtest runs no Deployment controller: report it available.
		dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		reconcileOnce()
		Expect(ready().Status).To(Equal(metav1.ConditionTrue))
		Expect(ready().Reason).To(Equal(reasonConnectorRunning))

		// A rotated credential restarts the connector.
		before := deployment().Spec.Template.Annotations["agentidp.io/credentials-version"]
		secret.Data[platformv1beta1.RuntimeConnectorCredentialKey] = []byte("mul_y")
		Expect(k8sClient.Update(ctx, secret)).To(Succeed())
		reconcileOnce()
		Expect(deployment().Spec.Template.Annotations["agentidp.io/credentials-version"]).NotTo(Equal(before))
	})

	It("keeps the connector's own status when it writes its Ready condition", func() {
		status := &connector.Status{Client: k8sClient, Namespace: ns, Name: rc.Name, Clock: time.Now}
		status.Registered(context.Background(), []platformv1beta1.ConnectorRuntimeStatus{{Name: "Agent-IDP coder", ID: "rt-1"}}, nil)
		status.Active(context.Background(), 2)
		// The first heartbeat reaches the status at once, though the status was just written.
		status.Heartbeat(context.Background())
		reconcileOnce() // AgentNotFound: the operator writes Ready False
		live := liveConnector(rc)
		Expect(live.Status.LastHeartbeat).NotTo(BeNil())
		Expect(live.Status.Runtimes).To(Equal([]platformv1beta1.ConnectorRuntimeStatus{{Name: "Agent-IDP coder", ID: "rt-1"}}))
		Expect(live.Status.ActiveTasks).To(Equal(int32(2)))
		types := make([]string, 0, len(live.Status.Conditions))
		for _, c := range live.Status.Conditions {
			types = append(types, c.Type)
		}
		Expect(types).To(ConsistOf("Ready", connector.ConditionRegistered))
		Expect(live.Status.ObservedGeneration).To(Equal(live.Generation))

		status.Active(context.Background(), 0)
		Expect(ready().Reason).To(Equal(reasonConnectorAgentNotFound))
	})

	It("maps an agent to the connectors that run it", func() {
		Expect(r.connectorsOf(ctx, &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "coder"}})).To(HaveLen(1))
		Expect(r.connectorsOf(ctx, &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "other"}})).To(BeEmpty())
	})

	It("says so when the operator runs without a connector image", func() {
		r.Image = ""
		reconcileOnce()
		Expect(ready().Reason).To(Equal(reasonConnectorNotConfigured))
	})
})

func liveConnector(rc *platformv1beta1.RuntimeConnector) *platformv1beta1.RuntimeConnector {
	live := &platformv1beta1.RuntimeConnector{}
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rc), live)).To(Succeed())
	return live
}

// withEndpoint is the agent with a gateway endpoint in its status (written by Status().Update).
func withEndpoint(ns, name string) *platformv1beta1.ManagedAgent {
	ma := &platformv1beta1.ManagedAgent{}
	Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, ma)).To(Succeed())
	ma.Status.Endpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local/a2a/" + ns + "/" + name + "/"
	Expect(k8sClient.Status().Update(ctx, ma)).To(Succeed())
	Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, ma)).To(Succeed())
	return ma
}
