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
	"os"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/backends/vllmstandalone"
	"github.com/intutic/agent-idp/pkg/efficiency"
	"github.com/intutic/agent-idp/pkg/promq"
)

// The GPU rules on what a real card and real engines did: hack/gpu-gate/gate.sh runs those, and
// Prometheus, where there is a GPU but no Kubernetes node. The pools and their pods are objects only.
//
//	GPU_GATE_WANT  each pool, its engine, how it shares the card if it does, and its one finding:
//	               "a/vllm=OversizedAccelerator,b/vllm/timeslice=" (b: none)
var _ = Describe("Efficiency findings from a real GPU", func() {
	It("judges the pools as their engines and the card were used", func(ctx SpecContext) {
		address := os.Getenv("GPU_GATE_PROMETHEUS")
		if address == "" {
			Skip("GPU_GATE_PROMETHEUS is not set: hack/gpu-gate/gate.sh runs this")
		}
		window, err := time.ParseDuration(os.Getenv("GPU_GATE_WINDOW"))
		Expect(err).NotTo(HaveOccurred())
		hourly, err := strconv.ParseFloat(os.Getenv("GPU_GATE_USD_PER_HOUR"), 64)
		Expect(err).NotTo(HaveOccurred())
		prometheus, err := promq.New(address)
		Expect(err).NotTo(HaveOccurred())

		const ns = "gpu-gate"
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		costs := &fakeEfficiencySources{costs: map[string]efficiency.Cost{}}
		want := map[string]string{}
		for entry := range strings.SplitSeq(os.Getenv("GPU_GATE_WANT"), ",") {
			target, finding, _ := strings.Cut(entry, "=")
			name, engine, _ := strings.Cut(target, "/")
			engine, sharing, _ := strings.Cut(engine, "/")
			want[name] = finding
			pool := &platformv1beta1.ModelPool{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Spec: platformv1beta1.ModelPoolSpec{
				BaseModel: name, ArtifactRef: "qwen", Hardware: &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 1, Fractional: sharing},
				Serving:     platformv1beta1.ModelPoolServing{Mode: servingModeStandalone, Engine: engine},
				Autoscaling: platformv1beta1.ModelPoolAutoscaling{MinReplicas: 1, MaxReplicas: 1, TargetQueueDepth: 4}}}
			Expect(k8sClient.Create(ctx, pool)).To(Succeed())
			pool.Status.Conditions = []metav1.Condition{{Type: platformv1beta1.ConditionServing, Status: metav1.ConditionTrue, Reason: "Serving",
				LastTransitionTime: metav1.NewTime(time.Now().Add(-24 * time.Hour))}}
			Expect(k8sClient.Status().Update(ctx, pool)).To(Succeed())

			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: vllmstandalone.DeploymentName(pool) + "-6d9f7c5b8d-abcde",
				Labels: map[string]string{platformv1beta1.LabelModelPool: name}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: engine, Image: engine}}}}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			costs.costs[ns+"/"+pod.Name] = efficiency.Cost{GPU: efficiency.Known(hourly), Total: efficiency.Known(hourly)}
		}

		e := &EfficiencyEvaluator{Client: k8sClient, Reader: k8sClient, Recorder: record.NewFakeRecorder(100), Namespace: ns, Utilization: prometheus, Costs: costs,
			Settings: EfficiencySettings{Enabled: true, Interval: time.Minute, IdleWindow: window, SizingWindow: window, CostProvider: "opencost"}}
		Expect(e.EvaluateOnce(ctx)).To(Succeed())
		for name, finding := range want {
			var report platformv1beta1.EfficiencyReport
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "modelpool-" + name}, &report)).To(Succeed())
			said, err := yaml.Marshal(report.Status)
			Expect(err).NotTo(HaveOccurred())
			GinkgoWriter.Printf("--- %s\n%s", name, said)
			types := make([]string, 0, len(report.Status.Findings))
			for _, f := range report.Status.Findings {
				types = append(types, string(f.Type))
			}
			Expect(strings.Join(types, " ")).To(Equal(finding), "%s:\n%s", name, said)
		}
	})
})
