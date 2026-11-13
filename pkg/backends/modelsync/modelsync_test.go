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
	opts := Options{ClientImage: "rclone/rclone:x", Endpoint: "http://minio.agentidp-system.svc.cluster.local:9000", Region: "us-east-1"}
	load := Plan(pool(true), "qwen-artifact", "s3://models/team-a/qwen-artifact", "Qwen/Qwen2.5-0.5B-Instruct", opts)
	if !load.Synced() || load.Ref != "/models/qwen-artifact" {
		t.Fatalf("a store artifact must be synced and loaded from the cache: %+v", load)
	}
	wantCopy := `rclone copy --quiet "store:models/team-a/qwen-artifact" "/models/qwen-artifact"`
	if load.Init.Image != opts.ClientImage || !strings.Contains(load.Init.Command[2], wantCopy) {
		t.Fatalf("init container = %+v", load.Init)
	}
	env := map[string]corev1.EnvVar{}
	for _, e := range load.Init.Env {
		env[e.Name] = e
	}
	ref := env["RCLONE_CONFIG_STORE_ACCESS_KEY_ID"].ValueFrom
	if ref == nil || ref.SecretKeyRef.Name != CredentialsSecretName || ref.SecretKeyRef.Key != CredentialsUserKey {
		t.Fatalf("credentials must come from the mirrored store Secret: %+v", load.Init.Env)
	}
	if env["RCLONE_CONFIG_STORE_PROVIDER"].Value != "Other" || env["RCLONE_CONFIG_STORE_ENDPOINT"].Value != opts.Endpoint ||
		env["RCLONE_CONFIG_STORE_FORCE_PATH_STYLE"].Value != "true" {
		t.Fatalf("an endpoint is an S3-compatible store, addressed path-style: %+v", load.Init.Env)
	}
	if sc := load.Init.SecurityContext; sc == nil || *sc.RunAsUser != 1001 || *sc.RunAsGroup != 1001 {
		t.Fatalf("the sync runs as the sync group: %+v", sc)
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

func TestPlanSignsAsTheNamedProvider(t *testing.T) {
	load := Plan(pool(false), "a", "s3://b/ns/a", "org/model",
		Options{ClientImage: "rclone", Endpoint: "https://storage.googleapis.com", Provider: "GCS"})
	got := map[string]string{}
	for _, e := range load.Init.Env {
		got[e.Name] = e.Value
	}
	if got["RCLONE_CONFIG_STORE_PROVIDER"] != "GCS" || got["RCLONE_CONFIG_STORE_NO_CHECK_BUCKET"] != "true" {
		t.Errorf("provider and bucket check: %v", got)
	}
}

func TestPlanWithoutAnEndpointSyncsFromAWSS3(t *testing.T) {
	load := Plan(pool(false), "a", "s3://my-bucket/ns/a", "org/model", Options{ClientImage: "rclone", Region: "eu-west-1"})
	for _, e := range load.Init.Env {
		switch e.Name {
		case "RCLONE_CONFIG_STORE_PROVIDER":
			if e.Value != "AWS" {
				t.Errorf("no endpoint means AWS S3, got provider %q", e.Value)
			}
		case "RCLONE_CONFIG_STORE_ENDPOINT":
			t.Error("no endpoint is set for AWS S3")
		case "RCLONE_CONFIG_STORE_REGION":
			if e.Value != "eu-west-1" {
				t.Errorf("region %q", e.Value)
			}
		}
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
	Plan(cached, "a", "s3://models/ns/a", "org/model", Options{ClientImage: "rclone", Endpoint: "http://minio:9000"}).Attach(&spec)
	if spec.SecurityContext == nil || spec.SecurityContext.FSGroup == nil || *spec.SecurityContext.FSGroup != 1001 {
		t.Fatalf("a synced cache PVC must be handed to the sync image's group: %+v", spec.SecurityContext)
	}
	uncached := cached.DeepCopy()
	uncached.Spec.Storage = nil
	var plain corev1.PodSpec
	Plan(uncached, "a", "s3://models/ns/a", "org/model", Options{ClientImage: "rclone", Endpoint: "http://minio:9000"}).Attach(&plain)
	if plain.SecurityContext != nil {
		t.Fatalf("an emptyDir needs no fsGroup: %+v", plain.SecurityContext)
	}
}

func TestAttach_AssignedIDsLeavesUserAndFSGroupToTheCluster(t *testing.T) {
	cached := &platformv1beta1.ModelPool{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"},
		Spec: platformv1beta1.ModelPoolSpec{Storage: &platformv1beta1.ModelPoolStorage{Cache: &platformv1beta1.ModelPoolCache{Size: resource.MustParse("5Gi")}}}}
	var spec corev1.PodSpec
	Plan(cached, "a", "s3://models/ns/a", "org/model", Options{ClientImage: "rclone", Endpoint: "http://minio:9000", AssignedIDs: true}).Attach(&spec)
	if spec.SecurityContext != nil && spec.SecurityContext.FSGroup != nil {
		t.Errorf("OpenShift assigns the fsGroup; got %d", *spec.SecurityContext.FSGroup)
	}
	sc := spec.InitContainers[0].SecurityContext
	if sc.RunAsUser != nil || sc.RunAsGroup != nil || sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot {
		t.Errorf("the sync keeps runAsNonRoot and takes its user from the namespace: %+v", sc)
	}
}
