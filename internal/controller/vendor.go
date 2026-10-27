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
	"fmt"
	"path"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/guardrails/intuticshim"
	"github.com/intutic/agent-idp/pkg/modelvendor"
)

// A vendor-hosted model (spec.model.backend Vendor) reaches the vendor through the agent's
// egress gateway, which terminates the vendor's TLS with a CA of the agent's own and holds its
// credential (pkg/modelvendor, intuticshim.Interceptor). The sandbox gets the CA's certificate
// and a placeholder; the gateway pod gets the CA's key and the credential.

// The gateway pod's volumes, and the key the sandbox's ConfigMap holds the certificate under.
const (
	egressCAVolume         = "egress-ca"
	vendorCredentialVolume = "vendor-credential"
	egressCACertKey        = "ca.crt"
)

func isVendorModel(ma *platformv1beta1.ManagedAgent) bool {
	return ma.Spec.Model.Backend == platformv1beta1.ModelBackendVendor && ma.Spec.Model.Vendor != nil
}

// egressCASecretName holds the agent's CA (tls.crt, tls.key), for its gateway only.
func egressCASecretName(ma *platformv1beta1.ManagedAgent) string { return ma.Name + "-egress-ca" }

// egressCACertConfigMapName holds the CA's certificate alone, for its sandbox.
func egressCACertConfigMapName(ma *platformv1beta1.ManagedAgent) string {
	return ma.Name + "-egress-ca-cert"
}

// vendorGatewayConfig is what the gateway intercepts for ma: the vendor's hosts and credential
// headers, and an endpoint override from the operator's EndpointsConfigMap.
func vendorGatewayConfig(ctx context.Context, c client.Reader, systemNamespace string, ma *platformv1beta1.ManagedAgent) (*intuticshim.VendorConfig, error) {
	v, ok := modelvendor.Lookup(ma.Spec.Model.Vendor.Name)
	if !ok {
		return nil, &modelTargetError{Reason: "VendorUnknown", Message: "model.vendor " + ma.Spec.Model.Vendor.Name + " is not a vendor this operator knows"}
	}
	cfg := &intuticshim.VendorConfig{Name: v.Name, Hosts: v.Hosts}
	if v.Placeholder {
		cfg.Placeholder = modelvendor.PlaceholderKey
	}
	for _, cred := range v.Credentials {
		cfg.Credentials = append(cfg.Credentials, intuticshim.VendorCredential{Header: cred.Header, Prefix: cred.Prefix})
	}
	cm := &corev1.ConfigMap{}
	switch err := c.Get(ctx, client.ObjectKey{Namespace: systemNamespace, Name: modelvendor.EndpointsConfigMap}, cm); {
	case apierrors.IsNotFound(err):
		return cfg, nil
	case err != nil:
		return nil, fmt.Errorf("reading vendor endpoints: %w", err)
	}
	endpoints, err := modelvendor.ParseEndpoints(cm.Data)
	if err != nil {
		return nil, &modelTargetError{Reason: "VendorEndpointsInvalid", Message: fmt.Sprintf("ConfigMap %s/%s: %v", systemNamespace, modelvendor.EndpointsConfigMap, err)}
	}
	if ep, ok := endpoints[v.Name]; ok {
		cfg.Upstream, cfg.UpstreamCAPEM = ep.Upstream, ep.CAPEM
	}
	return cfg, nil
}

// ensureEgressCA makes sure ma's CA exists for hosts, minting it again when it is missing, near
// its end, or made for other hosts, and copies its certificate into the sandbox's ConfigMap.
func (g guardianRenderer) ensureEgressCA(ctx context.Context, ma *platformv1beta1.ManagedAgent, hosts []string) error {
	secret := &corev1.Secret{}
	err := g.Client.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: egressCASecretName(ma)}, secret)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("reading the egress CA: %w", err)
	}
	certPEM, keyPEM := secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey]
	if apierrors.IsNotFound(err) || len(keyPEM) == 0 || modelvendor.CANeedsRenewal(certPEM, hosts, time.Now()) {
		if certPEM, keyPEM, err = modelvendor.NewCA(ma.Namespace+"/"+ma.Name, hosts, time.Now()); err != nil {
			return fmt.Errorf("minting the egress CA: %w", err)
		}
	}
	objects := []client.Object{
		&corev1.Secret{
			TypeMeta:   metav1.TypeMeta{Kind: "Secret", APIVersion: "v1"},
			ObjectMeta: metav1.ObjectMeta{Name: egressCASecretName(ma), Namespace: ma.Namespace, Labels: map[string]string{platformv1beta1.LabelAgent: ma.Name}},
			Type:       corev1.SecretTypeTLS,
			Data:       map[string][]byte{corev1.TLSCertKey: certPEM, corev1.TLSPrivateKeyKey: keyPEM},
		},
		&corev1.ConfigMap{
			TypeMeta:   metav1.TypeMeta{Kind: "ConfigMap", APIVersion: "v1"},
			ObjectMeta: metav1.ObjectMeta{Name: egressCACertConfigMapName(ma), Namespace: ma.Namespace, Labels: map[string]string{platformv1beta1.LabelAgent: ma.Name}},
			Data:       map[string]string{egressCACertKey: string(certPEM)},
		},
	}
	for _, obj := range objects {
		if err := g.Applier.Apply(ctx, obj, ma); err != nil {
			return fmt.Errorf("applying the egress CA %s: %w", obj.GetName(), err)
		}
	}
	return nil
}

// vendorCredentialPresent reports a vendor agent whose credential Secret key does not exist yet.
func vendorCredentialPresent(ctx context.Context, c client.Reader, ma *platformv1beta1.ManagedAgent) error {
	ref := ma.Spec.Model.Vendor.CredentialSecretRef
	secret := &corev1.Secret{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: ref.Name}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return &modelTargetError{Reason: "VendorCredentialMissing", Message: "Secret " + ref.Name + " (model.vendor.credentialSecretRef) does not exist"}
		}
		return fmt.Errorf("reading the vendor credential: %w", err)
	}
	if len(secret.Data[ref.Key]) == 0 {
		return &modelTargetError{Reason: "VendorCredentialMissing", Message: "Secret " + ref.Name + " has no key " + ref.Key}
	}
	return nil
}

// withVendorMounts gives the gateway container ma's CA (key included) and the vendor's
// credential, and the identity its decision logs and approval holds carry.
func withVendorMounts(c *corev1.Container, pod *corev1.PodSpec, ma *platformv1beta1.ManagedAgent, opts guardianIdentity) {
	ref := ma.Spec.Model.Vendor.CredentialSecretRef
	pod.Volumes = append(pod.Volumes,
		corev1.Volume{Name: egressCAVolume, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: egressCASecretName(ma)}}},
		corev1.Volume{Name: vendorCredentialVolume, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: ref.Name, Items: []corev1.KeyToPath{{Key: ref.Key, Path: intuticshim.VendorCredentialFile}},
		}}},
	)
	c.VolumeMounts = append(c.VolumeMounts,
		corev1.VolumeMount{Name: egressCAVolume, MountPath: intuticshim.EgressCADir, ReadOnly: true},
		corev1.VolumeMount{Name: vendorCredentialVolume, MountPath: intuticshim.VendorCredentialDir, ReadOnly: true},
	)
	c.Args = append(c.Args,
		"-egress-ca-cert="+path.Join(intuticshim.EgressCADir, corev1.TLSCertKey),
		"-egress-ca-key="+path.Join(intuticshim.EgressCADir, corev1.TLSPrivateKeyKey),
		"-vendor-credential="+path.Join(intuticshim.VendorCredentialDir, intuticshim.VendorCredentialFile),
	)
	c.Env = append(c.Env, opts.env()...)
}

// guardianIdentity is the env a guardian process reports decisions and holds under: the same
// variables the sidecar reads (sandbox.GuardianEnv), without its upstream, and where the egress
// gateway posts its account of the vendor's traffic (GUARDIAN_USAGE_URL: usage-ingest's
// /v1/traces, beside the /v1/decisions endpoint the decision logs go to).
type guardianIdentity struct {
	namespace, agent, tenant, approvalsURL, decisionLogURL string
}

func (o guardianIdentity) usageURL() string {
	if o.decisionLogURL == "" {
		return ""
	}
	return strings.TrimSuffix(o.decisionLogURL, "/v1/decisions") + "/v1/traces"
}

func (o guardianIdentity) env() []corev1.EnvVar {
	env := []corev1.EnvVar{{Name: "GUARDIAN_NAMESPACE", Value: o.namespace}, {Name: "GUARDIAN_AGENT_NAME", Value: o.agent}}
	// In a fixed order: the Deployment is applied every reconcile, and a reordered env rolls it.
	for _, kv := range [][2]string{
		{"GUARDIAN_TENANT", o.tenant}, {"GUARDIAN_APPROVALS_API_URL", o.approvalsURL}, {"GUARDIAN_DECISION_LOG_URL", o.decisionLogURL},
		{"GUARDIAN_USAGE_URL", o.usageURL()},
	} {
		if kv[1] != "" {
			env = append(env, corev1.EnvVar{Name: kv[0], Value: kv[1]})
		}
	}
	return env
}
