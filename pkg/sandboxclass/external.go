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

package sandboxclass

import (
	"context"
	"fmt"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// Reasons an external class is not Ready.
const (
	ReasonProviderNotInstalled  = "ProviderNotInstalled"
	ReasonContractMissing       = "ContractMissing"
	ReasonTemplateMissing       = "TemplateMissing"
	ReasonControllerUnavailable = "ProviderControllerUnavailable"
)

// crdGVK is CustomResourceDefinition, read unstructured so no scheme needs apiextensions.
var crdGVK = schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"}

// ExternalKinds are an external class's kinds, at the contract versions their CRDs name.
type ExternalKinds struct {
	Template schema.GroupVersionKind
	Sandbox  schema.GroupVersionKind
	// SandboxResource is the sandbox kind's plural resource name, for RBAC.
	SandboxResource string
	// Controller is the provider's controller Deployment, from the sandbox CRD's annotation.
	Controller client.ObjectKey
}

// ResolveExternal finds ext's template and sandbox kinds from their CRDs: each must be served and
// carry the contract label naming a version it serves; the sandbox CRD names the controller. A
// problem says why the class cannot run here.
func ResolveExternal(ctx context.Context, c client.Reader, mapper meta.RESTMapper, ext *platformv1beta1.SandboxClassExternal) (
	*ExternalKinds, *Problem, error) {
	ref := ext.TemplateRef
	out := &ExternalKinds{}
	for i, kind := range []string{ref.Kind, strings.TrimSuffix(ref.Kind, "Template")} {
		gk := schema.GroupKind{Group: ref.APIGroup, Kind: kind}
		mapping, err := mapper.RESTMapping(gk)
		if meta.IsNoMatchError(err) {
			return nil, &Problem{ReasonProviderNotInstalled, fmt.Sprintf("provider %s: kind %s is not served here", ext.ControllerName, gk)}, nil
		}
		if err != nil {
			return nil, nil, err
		}
		crd := &unstructured.Unstructured{}
		crd.SetGroupVersionKind(crdGVK)
		name := mapping.Resource.Resource + "." + ref.APIGroup
		if err := c.Get(ctx, client.ObjectKey{Name: name}, crd); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, &Problem{ReasonProviderNotInstalled, fmt.Sprintf("provider %s: no CustomResourceDefinition %s", ext.ControllerName, name)}, nil
			}
			return nil, nil, fmt.Errorf("reading CustomResourceDefinition %s: %w", name, err)
		}
		version, problem := contractVersion(crd)
		if problem != nil {
			return nil, problem, nil
		}
		gvk := gk.WithVersion(version)
		if i == 0 {
			out.Template = gvk
			continue
		}
		out.Sandbox, out.SandboxResource = gvk, mapping.Resource.Resource
		ns, dep, ok := strings.Cut(crd.GetAnnotations()[platformv1beta1.SandboxControllerAnnotation], "/")
		if !ok || ns == "" || dep == "" {
			return nil, &Problem{ReasonContractMissing, fmt.Sprintf("CustomResourceDefinition %s has no %s annotation naming its controller (<namespace>/<Deployment>)",
				crd.GetName(), platformv1beta1.SandboxControllerAnnotation)}, nil
		}
		out.Controller = client.ObjectKey{Namespace: ns, Name: dep}
	}
	return out, nil, nil
}

// contractVersion is the first version the CRD's contract label lists that the CRD serves.
func contractVersion(crd *unstructured.Unstructured) (string, *Problem) {
	listed := crd.GetLabels()[platformv1beta1.SandboxContractLabel]
	if listed == "" {
		return "", &Problem{ReasonContractMissing, fmt.Sprintf(
			"CustomResourceDefinition %s does not carry the label %s: it does not implement the Sandbox Provider Contract",
			crd.GetName(), platformv1beta1.SandboxContractLabel)}
	}
	versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
	var served []string
	for _, v := range versions {
		if m, ok := v.(map[string]any); ok && m["served"] == true {
			served = append(served, fmt.Sprint(m["name"]))
		}
	}
	for v := range strings.SplitSeq(listed, "_") {
		if slices.Contains(served, v) {
			return v, nil
		}
	}
	return "", &Problem{ReasonContractMissing, fmt.Sprintf(
		"CustomResourceDefinition %s serves none of the contract versions its label lists (%s)", crd.GetName(), listed)}
}

// ExternalTemplate reads the class's template object and returns its spec.template.spec.
func ExternalTemplate(ctx context.Context, c client.Reader, kinds *ExternalKinds, ref platformv1beta1.SandboxTemplateRef) (map[string]any, *Problem, error) {
	tmpl := &unstructured.Unstructured{}
	tmpl.SetGroupVersionKind(kinds.Template)
	if err := c.Get(ctx, client.ObjectKey{Name: ref.Name}, tmpl); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, &Problem{ReasonTemplateMissing, fmt.Sprintf("%s %s does not exist", ref.Kind, ref.Name)}, nil
		}
		return nil, nil, fmt.Errorf("reading %s %s: %w", ref.Kind, ref.Name, err)
	}
	spec, _, err := unstructured.NestedMap(tmpl.Object, "spec", "template", "spec")
	if err != nil {
		return nil, &Problem{ReasonTemplateMissing, fmt.Sprintf("%s %s: spec.template.spec is not an object", ref.Kind, ref.Name)}, nil
	}
	if spec == nil {
		spec = map[string]any{}
	}
	return spec, nil, nil
}

// ControllerAvailable reports whether the provider's controller Deployment is Available.
func ControllerAvailable(ctx context.Context, c client.Reader, key client.ObjectKey) (bool, error) {
	dep := &appsv1.Deployment{}
	if err := c.Get(ctx, key, dep); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	for _, cond := range dep.Status.Conditions {
		if cond.Type == appsv1.DeploymentAvailable && cond.Status == "True" {
			return true, nil
		}
	}
	return false, nil
}
