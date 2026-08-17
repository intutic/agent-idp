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

// Package serveconfig renders a RayService's spec.serveConfigV2 — a YAML-as-string field,
// not a structured one (verified against KubeRay v1.6.2's RayService CRD) — from typed Go
// structs, never text/template, per the implementation plan's explicit instruction. This
// is the ONE place in the M8 adapter that produces an opaque string rather than an
// unstructured map: everything else (pkg/ray's RayService builder) follows the D5
// SSA-discipline pattern of minimal unstructured maps, but serveConfigV2's own content is,
// from Kubernetes' perspective, just string data — Ray Serve (not any Kubernetes
// controller) is the one that parses and acts on it.
//
// The rendered shape targets Ray Serve LLM's own app builder (ray.serve.llm:
// build_openai_app), which takes a list of LLMConfig objects. Autoscaling bounds live
// here, in deployment_config.autoscaling_config, NOT in the RayService's rayClusterConfig
// worker replica fields — a load-bearing distinction verified against KubeRay's own
// behavior: serveConfigV2 edits apply in place on every reconcile, but rayClusterConfig
// replica-count fields are read once at RayCluster creation and never propagated on
// update (see pkg/ray's package doc for the full detail this drives in the RayService
// builder).
package serveconfig

import "sigs.k8s.io/yaml"

// Config is the top-level Ray Serve multi-application config (serveConfigV2's root).
type Config struct {
	Applications []Application `json:"applications"`
}

// Application is one Ray Serve application entry. This adapter always renders exactly
// one, built by Ray Serve LLM's own OpenAI-compatible app factory.
type Application struct {
	Name        string `json:"name"`
	ImportPath  string `json:"import_path"`
	RoutePrefix string `json:"route_prefix"`
	Args        Args   `json:"args"`
}

// Args are the keyword arguments passed to import_path's builder function.
type Args struct {
	LLMConfigs []LLMConfig `json:"llm_configs"`
}

// LLMConfig mirrors Ray Serve LLM's LLMConfig — one base model (and, when adapters are
// configured, its LoRA registry) served by this application.
type LLMConfig struct {
	ModelLoadingConfig ModelLoadingConfig `json:"model_loading_config"`
	DeploymentConfig   DeploymentConfig   `json:"deployment_config"`
	// EngineKwargs carries vLLM engine options (e.g. quantization). Omitted entirely
	// when there are none — an empty map would render as "engine_kwargs: {}", which is
	// harmless to Ray Serve LLM but noisy in the golden files and diffs.
	EngineKwargs map[string]any `json:"engine_kwargs,omitempty"`
	// LoraConfig is nil unless the pool has at least one adapter configured.
	LoraConfig *LoraConfig `json:"lora_config,omitempty"`
}

// ModelLoadingConfig identifies the base model and where to load it from.
type ModelLoadingConfig struct {
	ModelID     string `json:"model_id"`
	ModelSource string `json:"model_source"`
}

// DeploymentConfig wraps Ray Serve's own per-deployment autoscaling knobs.
type DeploymentConfig struct {
	AutoscalingConfig AutoscalingConfig `json:"autoscaling_config"`
}

// AutoscalingConfig is Ray Serve's request-driven autoscaler configuration —
// ModelPoolAutoscaling's direct translation. MinReplicas 0 is how scale-to-zero is
// actually expressed for a Ray Serve *deployment*; the RayCluster's own worker group
// additionally needs enableInTreeAutoscaling (see pkg/ray's RayService builder) for the
// underlying Kubernetes Pods to actually disappear once Serve scales a replica down.
type AutoscalingConfig struct {
	MinReplicas           int32 `json:"min_replicas"`
	MaxReplicas           int32 `json:"max_replicas"`
	TargetOngoingRequests int32 `json:"target_ongoing_requests"`
}

// LoraConfig points Ray Serve LLM at a shared S3 prefix it scans for adapters, one
// subdirectory per adapter id, uploaded by convention (see M10b's export-publish
// pipeline) rather than referenced individually here — Ray Serve LLM's own
// dynamic_lora_loading_path contract is a directory, not a per-adapter file list.
type LoraConfig struct {
	DynamicLoraLoadingPath   string `json:"dynamic_lora_loading_path"`
	MaxNumAdaptersPerReplica int32  `json:"max_num_adapters_per_replica,omitempty"`
}

// engineKwargQuantization is the vLLM engine_kwargs key this renderer sets when a pool
// requests a non-default quantization profile.
const engineKwargQuantization = "quantization"

// engineKwargEnableLora is the vLLM engine_kwargs key that must be true for the engine to
// accept LoRA requests at all — found live (M12b): configuring lora_config alone is not
// enough. Ray Serve LLM successfully discovers adapters under dynamic_lora_loading_path
// and lists them at /v1/models regardless of this flag, which made the gap easy to miss
// short of an actual inference call — every request to an adapter model id 500s with
// "LoRA is not enabled. Use --enable-lora to enable LoRA." until this is set.
const engineKwargEnableLora = "enable_lora"

// quantizationNone is ModelPoolSpec.Quantization's "no quantization" enum value — omitted
// from engine_kwargs entirely rather than passed through, since vLLM's own default is
// "no quantization" and an explicit "none" string isn't a value vLLM's engine_kwargs
// recognizes.
const quantizationNone = "none"

// Render builds serveConfigV2's YAML string for one ModelPool. modelSource is the
// resolved, in-cluster-reachable storage location of the base model (a verified
// ModelArtifact's status.uri) — this package has no Kubernetes client of its own and
// never resolves that reference itself, keeping it a pure function golden-testable
// without a cluster. loraPrefix is the shared S3 prefix adapters are expected to be
// published under (empty when the pool has no adapters).
func Render(
	baseModel, modelSource string, autoscaling AutoscalingConfig,
	quantization, loraPrefix string, maxAdaptersPerReplica int32,
) (string, error) {
	llm := LLMConfig{
		ModelLoadingConfig: ModelLoadingConfig{ModelID: baseModel, ModelSource: modelSource},
		DeploymentConfig:   DeploymentConfig{AutoscalingConfig: autoscaling},
	}
	if quantization != "" && quantization != quantizationNone {
		llm.EngineKwargs = map[string]any{engineKwargQuantization: quantization}
	}
	if loraPrefix != "" {
		llm.LoraConfig = &LoraConfig{
			DynamicLoraLoadingPath:   loraPrefix,
			MaxNumAdaptersPerReplica: maxAdaptersPerReplica,
		}
		if llm.EngineKwargs == nil {
			llm.EngineKwargs = map[string]any{}
		}
		llm.EngineKwargs[engineKwargEnableLora] = true
	}

	cfg := Config{Applications: []Application{{
		Name:        "llm-app",
		ImportPath:  "ray.serve.llm:build_openai_app",
		RoutePrefix: "/",
		Args:        Args{LLMConfigs: []LLMConfig{llm}},
	}}}

	out, err := yaml.Marshal(cfg)
	if err != nil {
		return "", err
	}
	return string(out), nil
}
