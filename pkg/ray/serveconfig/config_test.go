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

package serveconfig

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// update regenerates testdata/*.yaml from the current Render output instead of comparing
// against it — run as `go test ./pkg/ray/serveconfig/ -run TestRender -update` after a
// deliberate, reviewed change to the rendered shape.
var update = flag.Bool("update", false, "update golden files")

const (
	testBaseModel   = "qwen-0.5b"
	testModelSource = "s3://models/default/qwen-0.5b"
)

func TestRender_Golden(t *testing.T) {
	cases := []struct {
		name         string
		golden       string
		baseModel    string
		modelSource  string
		autoscaling  AutoscalingConfig
		quantization string
		loraPrefix   string
		maxAdapters  int32
	}{
		{
			name:         "basic",
			golden:       "basic.yaml",
			baseModel:    testBaseModel,
			modelSource:  testModelSource,
			autoscaling:  AutoscalingConfig{MinReplicas: 1, MaxReplicas: 1, TargetOngoingRequests: 4},
			quantization: quantizationNone,
		},
		{
			name:         "scale-to-zero",
			golden:       "scale-to-zero.yaml",
			baseModel:    testBaseModel,
			modelSource:  testModelSource,
			autoscaling:  AutoscalingConfig{MinReplicas: 0, MaxReplicas: 4, TargetOngoingRequests: 4},
			quantization: quantizationNone,
		},
		{
			name:         "multi-lora",
			golden:       "multi-lora.yaml",
			baseModel:    testBaseModel,
			modelSource:  testModelSource,
			autoscaling:  AutoscalingConfig{MinReplicas: 1, MaxReplicas: 2, TargetOngoingRequests: 4},
			quantization: quantizationNone,
			loraPrefix:   "s3://models/loras/multi-lora-pool/",
			maxAdapters:  8,
		},
		{
			name:         "quantized",
			golden:       "quantized.yaml",
			baseModel:    testBaseModel,
			modelSource:  testModelSource,
			autoscaling:  AutoscalingConfig{MinReplicas: 1, MaxReplicas: 1, TargetOngoingRequests: 4},
			quantization: "awq",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Render(tc.baseModel, tc.modelSource, tc.autoscaling, tc.quantization, tc.loraPrefix, tc.maxAdapters)
			if err != nil {
				t.Fatalf("Render: %v", err)
			}

			path := filepath.Join("testdata", tc.golden)
			if *update {
				if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
					t.Fatalf("writing golden file: %v", err)
				}
				return
			}

			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("reading golden file %s: %v (run with -update to create it)", path, err)
			}
			if got != string(want) {
				t.Fatalf("Render(%s) does not match golden file %s\n--- got ---\n%s\n--- want ---\n%s", tc.name, path, got, want)
			}
		})
	}
}

// TestRender_QuantizationNoneOmitsEngineKwargs pins that the CRD default value "none"
// never leaks into engine_kwargs — vLLM has no "none" quantization value, only the
// absence of the key.
func TestRender_QuantizationNoneOmitsEngineKwargs(t *testing.T) {
	got, err := Render("m", "s3://x",
		AutoscalingConfig{MinReplicas: 1, MaxReplicas: 1, TargetOngoingRequests: 4}, quantizationNone, "", 0)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if strings.Contains(got, "engine_kwargs") {
		t.Fatalf("Render output contains engine_kwargs for quantization=none:\n%s", got)
	}
}

// TestRender_NoAdaptersOmitsLoraConfig pins that an empty loraPrefix produces no
// lora_config block at all, not an empty one.
func TestRender_NoAdaptersOmitsLoraConfig(t *testing.T) {
	got, err := Render("m", "s3://x",
		AutoscalingConfig{MinReplicas: 1, MaxReplicas: 1, TargetOngoingRequests: 4}, quantizationNone, "", 0)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if strings.Contains(got, "lora_config") {
		t.Fatalf("Render output contains lora_config with no adapters configured:\n%s", got)
	}
}
