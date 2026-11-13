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

// Package modelsync decides how a Standalone serving pod gets its model files: the plan the
// three engine builders (vLLM, SGLang, Ollama) share. An onboarded artifact lives in the
// platform's model store (ModelArtifact.status.uri, s3://...), so the pod runs an init
// container that mirrors that prefix into the pool's model directory before the engine
// starts and the engine loads a local path — the engine never reaches the internet or
// Hugging Face for weights. An Ollama library model (ollama://) is pulled by Ollama itself.
// The model directory is an emptyDir, or the pool's PersistentVolumeClaim when
// spec.storage.cache is set, in which case the sync (and the engines' own download caches)
// survive a pod restart.
package modelsync

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// CacheVolumeName and CacheMountPath are the model directory's volume and mount point in
// every Standalone pod; engines put their own caches under it too.
const (
	CacheVolumeName = "model-cache"
	CacheMountPath  = "/models"
	// InitContainerName is the sync init container.
	InitContainerName = "model-sync"
	// CredentialsSecretName is the Secret in the pool's namespace holding the object store's
	// credentials — a copy of the chart's objectStore credentials Secret the ModelPool
	// reconciler makes, since a Secret does not cross namespaces. Same keys as that Secret.
	CredentialsSecretName = "agentidp-model-store"
	CredentialsUserKey    = "accessKeyId"
	CredentialsPassword   = "secretAccessKey"
)

// PVCName is the pool's cache PersistentVolumeClaim.
func PVCName(pool *platformv1beta1.ModelPool) string { return pool.Name + "-cache" }

// Options are the platform-side inputs of a sync: the S3 client image and the store's address.
type Options struct {
	// ClientImage is the rclone image the init container runs.
	ClientImage string
	// Endpoint is the object store's S3 endpoint; empty means AWS S3 itself.
	Endpoint string
	// Region is the store's region (AWS S3 needs the bucket's).
	Region string
	// Provider is the kind of S3 store as rclone names it (AWS, GCS, Ceph, Minio, Other...):
	// stores differ in how they sign requests. Empty: AWS without an endpoint, Other with one.
	Provider string
	// AssignedIDs leaves the sync's user and the pod's fsGroup to the cluster: OpenShift's
	// restricted SecurityContextConstraints assign them from the namespace's range (the fsGroup
	// too, so the volume is still writable) and refuse any other.
	AssignedIDs bool
}

// Load is what an engine builder needs: the reference to load, and the sync to run first.
type Load struct {
	// Ref is what the engine loads: the local directory under CacheMountPath when the files
	// are synced from the store, otherwise the source reference as is (a Hugging Face repo
	// id the engine downloads itself, an Ollama library name it pulls).
	Ref string
	// Init is the sync init container; nil when there is nothing to sync.
	Init *corev1.Container
	// Volume is the model directory: the pool's cache PVC or an emptyDir.
	Volume corev1.Volume
	// assignedIDs is Options.AssignedIDs.
	assignedIDs bool
}

// Synced reports whether the engine loads files this plan mirrored from the store.
func (l Load) Synced() bool { return l.Init != nil }

// IsS3 reports whether uri names an object-store prefix.
func IsS3(uri string) bool { return strings.HasPrefix(uri, "s3://") }

// IsOllama reports whether uri names a model of the Ollama library.
func IsOllama(uri string) bool { return strings.HasPrefix(uri, "ollama://") }

// Plan builds the load plan for pool serving artifact: uri is ModelArtifact.status.uri and
// sourceRef its spec.source.ref (the fallback the engine resolves itself when the artifact
// was not put in the store).
func Plan(pool *platformv1beta1.ModelPool, artifactName, uri, sourceRef string, opts Options) Load {
	load := Load{Ref: sourceRef, Volume: cacheVolume(pool), assignedIDs: opts.AssignedIDs}
	switch {
	case IsS3(uri):
		dest := CacheMountPath + "/" + artifactName
		load.Ref = dest
		load.Init = initContainer(uri, dest, opts)
	case IsOllama(uri):
		load.Ref = strings.TrimPrefix(uri, "ollama://")
	}
	return load
}

// initContainer mirrors uri into dest with rclone, configured from the environment as remote
// "store". `rclone copy` skips files already there unchanged, so a restarted pod on a persistent
// cache only copies what changed. Any S3-compatible store works: AWS S3 when no endpoint is
// set, otherwise the endpoint with path-style addressing, signed as opts.Provider expects.
func initContainer(uri, dest string, opts Options) *corev1.Container {
	bucketAndPrefix := strings.TrimPrefix(uri, "s3://")
	script := fmt.Sprintf(`set -e
mkdir -p %[2]q
rclone copy --quiet "store:%[1]s" %[2]q
echo "synced s3://%[1]s -> %[2]s"`, bucketAndPrefix, dest)
	secret := func(key string) *corev1.EnvVarSource {
		return &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: CredentialsSecretName}, Key: key}}
	}
	env := []corev1.EnvVar{
		{Name: "HOME", Value: "/tmp"},
		{Name: "RCLONE_CONFIG_STORE_TYPE", Value: "s3"},
		{Name: "RCLONE_CONFIG_STORE_ACCESS_KEY_ID", ValueFrom: secret(CredentialsUserKey)},
		{Name: "RCLONE_CONFIG_STORE_SECRET_ACCESS_KEY", ValueFrom: secret(CredentialsPassword)},
		{Name: "RCLONE_CONFIG_STORE_REGION", Value: opts.Region},
		// The bucket exists; checking for it would try to create it, which a bucket-scoped
		// credential may not do.
		{Name: "RCLONE_CONFIG_STORE_NO_CHECK_BUCKET", Value: "true"},
	}
	provider := opts.Provider
	switch {
	case provider != "":
	case opts.Endpoint == "":
		provider = "AWS"
	default:
		provider = "Other"
	}
	env = append(env, corev1.EnvVar{Name: "RCLONE_CONFIG_STORE_PROVIDER", Value: provider})
	if opts.Endpoint != "" {
		env = append(env,
			corev1.EnvVar{Name: "RCLONE_CONFIG_STORE_ENDPOINT", Value: opts.Endpoint},
			corev1.EnvVar{Name: "RCLONE_CONFIG_STORE_FORCE_PATH_STYLE", Value: "true"})
	}
	user, nonRoot := syncGroup, true
	sc := &corev1.SecurityContext{RunAsUser: &user, RunAsGroup: &user, RunAsNonRoot: &nonRoot}
	if opts.AssignedIDs {
		sc = &corev1.SecurityContext{RunAsNonRoot: &nonRoot}
	}
	return &corev1.Container{
		Name:    InitContainerName,
		Image:   opts.ClientImage,
		Command: []string{"/bin/sh", "-c", script},
		Env:     env,
		// The sync runs as syncGroup, so the model directory it creates belongs to that group.
		SecurityContext: sc,
		VolumeMounts:    []corev1.VolumeMount{{Name: CacheVolumeName, MountPath: CacheMountPath}},
	}
}

func cacheVolume(pool *platformv1beta1.ModelPool) corev1.Volume {
	if pool.Spec.Storage != nil && pool.Spec.Storage.Cache != nil {
		return corev1.Volume{Name: CacheVolumeName, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: PVCName(pool)}}}
	}
	return corev1.Volume{Name: CacheVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}
}

// Mount is the model directory mount every engine container carries.
func Mount() corev1.VolumeMount {
	return corev1.VolumeMount{Name: CacheVolumeName, MountPath: CacheMountPath}
}

// syncGroup is the user and group the sync runs as.
const syncGroup int64 = 1001

// Attach adds the plan's volume and init container to podSpec. A cache PVC is handed to the sync
// image's group (fsGroup): a freshly provisioned block volume is root-owned, so the non-root
// sync could not create the model directory on it (found live on GKE pd-standard, 2026-09-26 —
// kind's local-path volumes are world-writable and hid it). Engines running as root are unaffected.
func (l Load) Attach(podSpec *corev1.PodSpec) {
	podSpec.Volumes = append(podSpec.Volumes, l.Volume)
	if l.Init != nil {
		podSpec.InitContainers = append(podSpec.InitContainers, *l.Init)
		if l.Volume.PersistentVolumeClaim != nil && !l.assignedIDs {
			if podSpec.SecurityContext == nil {
				podSpec.SecurityContext = &corev1.PodSecurityContext{}
			}
			group, policy := syncGroup, corev1.FSGroupChangeOnRootMismatch
			podSpec.SecurityContext.FSGroup = &group
			podSpec.SecurityContext.FSGroupChangePolicy = &policy
		}
	}
}
