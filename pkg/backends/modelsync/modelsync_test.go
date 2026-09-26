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

package modelsync

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

func pool(cache bool) *platformv1beta1.ModelPool {
	p := &platformv1beta1.ModelPool{ObjectMeta: metav1.ObjectMeta{Name: "qwen", Namespace: "team-a"}}
	if cache {
		p.Spec.Storage = &platformv1beta1.ModelPoolStorage{Cache: &platformv1beta1.ModelPoolCache{Size: resource.MustParse("10Gi")}}
	}
	return p
}

func TestPlanSyncsAStoreArtifactIntoTheCache(t *testing.T) {
	opts := Options{MCImage: "bitnamilegacy/minio-client:x", Endpoint: "http://minio.agentidp-system.svc.cluster.local:9000"}
	load := Plan(pool(true), "qwen-artifact", "s3://models/team-a/qwen-artifact", "Qwen/Qwen2.5-0.5B-Instruct", opts)
	if !load.Synced() || load.Ref != "/models/qwen-artifact" {
		t.Fatalf("a store artifact must be synced and loaded from the cache: %+v", load)
	}
	wantMirror := `mc mirror --overwrite --quiet "store/models/team-a/qwen-artifact" "/models/qwen-artifact"`
	if load.Init.Image != opts.MCImage || !strings.Contains(load.Init.Command[2], wantMirror) {
		t.Fatalf("init container = %+v", load.Init)
	}
	if load.Init.Env[1].ValueFrom.SecretKeyRef.Name != CredentialsSecretName {
		t.Fatalf("credentials must come from the mirrored store Secret: %+v", load.Init.Env)
	}
	if load.Volume.PersistentVolumeClaim == nil || load.Volume.PersistentVolumeClaim.ClaimName != "qwen-cache" {
		t.Fatalf("a pool with spec.storage.cache mounts its PVC: %+v", load.Volume)
	}
	var podSpec corev1.PodSpec
	load.Attach(&podSpec)
	if len(podSpec.InitContainers) != 1 || len(podSpec.Volumes) != 1 {
		t.Fatalf("Attach must add the init container and the volume: %+v", podSpec)
	}
}

func TestPlanLeavesOllamaAndUnstoredModelsToTheEngine(t *testing.T) {
	load := Plan(pool(false), "a", "ollama://qwen2.5:0.5b", "qwen2.5:0.5b", Options{})
	if load.Synced() || load.Ref != "qwen2.5:0.5b" || load.Volume.EmptyDir == nil {
		t.Fatalf("an Ollama library model is pulled by the engine into an emptyDir: %+v", load)
	}
	load = Plan(pool(false), "a", "", "Qwen/Qwen2.5-0.5B-Instruct", Options{})
	if load.Synced() || load.Ref != "Qwen/Qwen2.5-0.5B-Instruct" {
		t.Fatalf("an artifact without a store URI is loaded by the engine from its source: %+v", load)
	}
}

func TestAttach_CachePVCIsHandedToTheSyncGroup(t *testing.T) {
	cached := &platformv1beta1.ModelPool{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"},
		Spec: platformv1beta1.ModelPoolSpec{Storage: &platformv1beta1.ModelPoolStorage{Cache: &platformv1beta1.ModelPoolCache{Size: resource.MustParse("5Gi")}}}}
	var spec corev1.PodSpec
	Plan(cached, "a", "s3://models/ns/a", "org/model", Options{MCImage: "mc", Endpoint: "http://minio:9000"}).Attach(&spec)
	if spec.SecurityContext == nil || spec.SecurityContext.FSGroup == nil || *spec.SecurityContext.FSGroup != 1001 {
		t.Fatalf("a synced cache PVC must be handed to the sync image's group: %+v", spec.SecurityContext)
	}
	uncached := cached.DeepCopy()
	uncached.Spec.Storage = nil
	var plain corev1.PodSpec
	Plan(uncached, "a", "s3://models/ns/a", "org/model", Options{MCImage: "mc", Endpoint: "http://minio:9000"}).Attach(&plain)
	if plain.SecurityContext != nil {
		t.Fatalf("an emptyDir needs no fsGroup: %+v", plain.SecurityContext)
	}
}
