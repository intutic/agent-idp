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

package v1beta1

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

var _ = Describe("ModelPool Webhook", func() {
	newPool := func(name, quantization string) *platformv1beta1.ModelPool {
		return &platformv1beta1.ModelPool{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: platformv1beta1.ModelPoolSpec{
				BaseModel:    "qwen3-8b-instruct",
				ArtifactRef:  "qwen3-8b-instruct",
				Quantization: quantization,
			},
		}
	}

	Context("hardware rules", func() {
		It("admits one share of a GPU and whole GPUs, and refuses several shares, a share of no GPU, and TPUs", func() {
			share := newPool(uniqueName("pool-mps"), "")
			share.Spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Fractional: "mps", Count: 1}
			Expect(k8sClient.Create(ctx, share)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(share) })

			shares := newPool(uniqueName("pool-ts2"), "")
			shares.Spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Fractional: "timeslice", Count: 2}
			Expect(k8sClient.Create(ctx, shares)).To(MatchError(ContainSubstring("fractional GPU sharing needs")))

			cpu := newPool(uniqueName("pool-mig-cpu"), "")
			cpu.Spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "none", Fractional: "mig"}
			Expect(k8sClient.Create(ctx, cpu)).To(MatchError(ContainSubstring("fractional GPU sharing needs")))

			tpu := newPool(uniqueName("pool-tpu"), "")
			tpu.Spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "tpu-v5e"}
			Expect(k8sClient.Create(ctx, tpu)).To(MatchError(ContainSubstring("runs on TPUs")))

			gpu := newPool(uniqueName("pool-gpu"), "")
			gpu.Spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 1}
			Expect(k8sClient.Create(ctx, gpu)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(gpu) })
		})

		It("admits a KAI share of a GPU on a Standalone pool, with its fraction, and nothing less", func() {
			kaiShare := func(name, fractional, fraction string) *platformv1beta1.ModelPool {
				p := newPool(uniqueName(name), "")
				p.Spec.Serving = platformv1beta1.ModelPoolServing{Mode: "Standalone"}
				p.Spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Fractional: fractional, GPUFraction: fraction, Count: 1}
				return p
			}
			half := kaiShare("pool-kai", "kai", "0.5")
			Expect(k8sClient.Create(ctx, half)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(half) })

			Expect(k8sClient.Create(ctx, kaiShare("pool-kai-nofrac", "kai", ""))).To(MatchError(ContainSubstring("fractional kai needs gpuFraction")))
			Expect(k8sClient.Create(ctx, kaiShare("pool-none-frac", "none", "0.5"))).To(MatchError(ContainSubstring("gpuFraction needs fractional kai, timeslice or mps")))
			for _, mode := range []string{"timeslice", "mps"} {
				shared := kaiShare("pool-"+mode+"-frac", mode, "0.45")
				Expect(k8sClient.Create(ctx, shared)).To(Succeed(), mode+": each replica keeps to its share of a node-shared GPU")
				DeferCleanup(func() { deleteAndWait(shared) })
			}
			for _, bad := range []string{"1", "0.0", "1.5", "0.5000", ".5"} {
				Expect(k8sClient.Create(ctx, kaiShare("pool-kai-bad", "kai", bad))).To(MatchError(ContainSubstring("gpuFraction")), bad)
			}
			ray := kaiShare("pool-kai-ray", "kai", "0.25")
			ray.Spec.Serving = platformv1beta1.ModelPoolServing{Mode: "RayService"}
			Expect(k8sClient.Create(ctx, ray)).To(MatchError(ContainSubstring("serves Standalone pools")))
		})
	})

	Context("quantization validation", func() {
		It("denies gguf on the vLLM and SGLang engines, allows it on ollama, and refuses a non-GGUF quantization on ollama", func() {
			pool := newPool(uniqueName("pool-gguf"), "gguf")
			err := k8sClient.Create(ctx, pool)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("ollama engine only"))

			ollama := newPool(uniqueName("pool-ollama-gguf"), "gguf")
			ollama.Spec.Serving = platformv1beta1.ModelPoolServing{Mode: "Standalone", Engine: platformv1beta1.ServingEngineOllama}
			Expect(k8sClient.Create(ctx, ollama)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(ollama) })

			library := newPool(uniqueName("pool-ollama-none"), "")
			library.Spec.Serving = platformv1beta1.ModelPoolServing{Mode: "Standalone", Engine: platformv1beta1.ServingEngineOllama}
			Expect(k8sClient.Create(ctx, library)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(library) })

			awq := newPool(uniqueName("pool-ollama-awq"), "awq")
			awq.Spec.Serving = platformv1beta1.ModelPoolServing{Mode: "Standalone", Engine: platformv1beta1.ServingEngineOllama}
			err = k8sClient.Create(ctx, awq)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("GGUF models only"))
		})

		It("allows fp8", func() {
			pool := newPool(uniqueName("pool-fp8"), "fp8")
			Expect(k8sClient.Create(ctx, pool)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(pool) })
		})

		It("allows the unset (none) default", func() {
			pool := newPool(uniqueName("pool-none"), "")
			Expect(k8sClient.Create(ctx, pool)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(pool) })
		})
	})

	Context("serving.engine (M8b)", func() {
		It("refuses sglang with mode=RayService: Ray Serve LLM is vLLM by construction", func() {
			pool := newPool(uniqueName("pool-ray-sglang"), "")
			pool.Spec.Serving = platformv1beta1.ModelPoolServing{Mode: "RayService", Engine: platformv1beta1.ServingEngineSGLang}
			err := k8sClient.Create(ctx, pool)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("serving.engine is only selectable with mode=Standalone"))
		})

		It("allows sglang with mode=Standalone, and vllm with either mode", func() {
			for _, serving := range []platformv1beta1.ModelPoolServing{
				{Mode: "Standalone", Engine: platformv1beta1.ServingEngineSGLang},
				{Mode: "Standalone", Engine: platformv1beta1.ServingEngineVLLM},
				{Mode: "RayService", Engine: platformv1beta1.ServingEngineVLLM},
				{Mode: "RayService"},
			} {
				pool := newPool(uniqueName("pool-engine"), "")
				pool.Spec.Serving = serving
				Expect(k8sClient.Create(ctx, pool)).To(Succeed(), "serving %+v", serving)
				DeferCleanup(func() { deleteAndWait(pool) })
			}
		})
	})

	Context("storage.cache", func() {
		It("refuses a ReadWriteOnce cache on a Standalone pool its HPA can scale past one pod", func() {
			pool := newPool(uniqueName("pool-rwo-hpa"), "")
			pool.Spec.Serving = platformv1beta1.ModelPoolServing{Mode: "Standalone", Engine: platformv1beta1.ServingEngineVLLM}
			pool.Spec.Autoscaling = platformv1beta1.ModelPoolAutoscaling{MinReplicas: 1, MaxReplicas: 3}
			pool.Spec.Storage = &platformv1beta1.ModelPoolStorage{Cache: &platformv1beta1.ModelPoolCache{Size: resource.MustParse("1Gi"), AccessMode: "ReadWriteOnce"}}
			err := k8sClient.Create(ctx, pool)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("this pool runs up to 3"))

			pool.Spec.Autoscaling.MaxReplicas = 1
			Expect(k8sClient.Create(ctx, pool)).To(Succeed(), "one replica, no HPA: the cache binds to its one pod")
			DeferCleanup(func() { deleteAndWait(pool) })
		})
	})

	Context("serving classes (M61)", func() {
		It("refuses adapters on a Standalone pool without a class, an unknown class, and adapters on a class that does not load them", func() {
			pool := newPool(uniqueName("pool-lora"), "")
			pool.Spec.Serving = platformv1beta1.ModelPoolServing{Mode: "Standalone"}
			pool.Spec.Adapters = []platformv1beta1.ModelPoolAdapter{{Name: "sql", ArtifactRef: "sql-lora"}}
			Expect(k8sClient.Create(ctx, pool)).To(MatchError(ContainSubstring("need serving.className")))

			pool.Spec.Serving.ClassName = uniqueName("missing")
			Expect(k8sClient.Create(ctx, pool)).To(MatchError(ContainSubstring("names no ServingClass")))

			noLoRA := &platformv1beta1.ServingClass{ObjectMeta: metav1.ObjectMeta{Name: uniqueName("aibrix-kpa")},
				Spec: platformv1beta1.ServingClassSpec{Provider: platformv1beta1.ServingProviderAIBrix,
					AIBrix: &platformv1beta1.ServingClassAIBrix{Autoscaler: platformv1beta1.AIBrixAutoscalerKPA}}}
			Expect(k8sClient.Create(ctx, noLoRA)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, noLoRA) })
			pool.Spec.Serving.ClassName = noLoRA.Name
			Expect(k8sClient.Create(ctx, pool)).To(MatchError(ContainSubstring("does not load adapters")))

			pool.Spec.Adapters = nil
			pool.Spec.Autoscaling = platformv1beta1.ModelPoolAutoscaling{MinReplicas: 1, MaxReplicas: 3, Metric: "QueueDepth", TargetQueueDepth: 4}
			Expect(k8sClient.Create(ctx, pool)).To(MatchError(ContainSubstring("would fight it")))

			pool.Spec.Autoscaling = platformv1beta1.ModelPoolAutoscaling{MinReplicas: 1, MaxReplicas: 3}
			Expect(k8sClient.Create(ctx, pool)).To(Succeed(), "warned (not Ready here), admitted")
			DeferCleanup(func() { deleteAndWait(pool) })
		})

		It("refuses on a nim class what a NIM does not do (M67)", func() {
			class := &platformv1beta1.ServingClass{ObjectMeta: metav1.ObjectMeta{Name: uniqueName("nim")},
				Spec: platformv1beta1.ServingClassSpec{Provider: platformv1beta1.ServingProviderNIM,
					NIM: &platformv1beta1.ServingClassNIM{AuthSecretName: "ngc-api", ImagePullSecretName: "ngc-pull"}}}
			Expect(k8sClient.Create(ctx, class)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
			pool := newPool(uniqueName("pool-nim"), "")
			pool.Spec.Serving = platformv1beta1.ModelPoolServing{Mode: "RayService", ClassName: class.Name}
			pool.Spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 1}
			// The CRD's own rule refuses these for every class, before the webhook.
			Expect(k8sClient.Create(ctx, pool)).To(MatchError(ContainSubstring("a nim class runs a NIM, its own engine")))
			pool.Spec.Serving.Mode = "Standalone"
			pool.Spec.Serving.Engine = platformv1beta1.ServingEngineSGLang
			Expect(k8sClient.Create(ctx, pool)).To(MatchError(ContainSubstring("needs serving.mode Standalone with engine vllm")))
			pool.Spec.Serving.Engine = ""
			pool.Spec.Quantization = "awq"
			Expect(k8sClient.Create(ctx, pool)).To(MatchError(ContainSubstring("picks its own precision")))
			pool.Spec.Quantization = ""
			pool.Spec.Serving.Engine = ""
			pool.Spec.Hardware = nil
			Expect(k8sClient.Create(ctx, pool)).To(MatchError(ContainSubstring("runs on a GPU")))
			pool.Spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 1}
			Expect(k8sClient.Create(ctx, pool)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(pool) })
		})
	})
})
