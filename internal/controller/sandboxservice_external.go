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

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/sandboxclass"
	"github.com/intutic/agent-idp/pkg/sandboxserver"
)

// A SandboxService on an external SandboxClass: its server keeps each sandbox as an object of the
// provider's sandbox kind (docs/spec/sandbox-provider-contract.md). The operator reads the class's
// template into the server's settings and grants the server a Role on that kind; the provider's
// ClusterRole, aggregated into the chart's agentidp-sandbox-providers, is what lets it.

// externalOptions readies ss on its external class: the provider's kinds and template. It answers
// the server's render options, or why the service cannot serve.
func (r *SandboxServiceReconciler) externalOptions(ctx context.Context, ss *platformv1beta1.SandboxService,
	class *platformv1beta1.SandboxClass) (*sandboxserver.ExternalOptions, string, string, error) {
	if ss.Spec.Flavor != platformv1beta1.SandboxServiceFlavorNative {
		return nil, reasonSandboxServiceInvalid, fmt.Sprintf("SandboxClass %s is an external class, which runs Native services only "+
			"(the Sandbox Provider Contract v1alpha1)", class.Name), nil
	}
	if r.Mapper == nil {
		return nil, reasonSandboxServiceNotConfigured, "this operator runs without a REST mapper for external sandbox kinds", nil
	}
	kinds, problem, err := sandboxclass.ResolveExternal(ctx, r.Client, r.Mapper, class.Spec.External)
	if err != nil || problem != nil {
		return nil, reasonOf(problem), messageOf(problem), err
	}
	spec, problem, err := sandboxclass.ExternalTemplate(ctx, r.Client, kinds, class.Spec.External.TemplateRef)
	if err != nil || problem != nil {
		return nil, reasonOf(problem), messageOf(problem), err
	}
	execImage := r.SubstrateExecImage // pinned by digest where the chart has it: a provider pulls it itself
	if execImage == "" {
		execImage = r.ExecImage
	}
	return &sandboxserver.ExternalOptions{
		Config: sandboxserver.ExternalConfig{APIVersion: kinds.Sandbox.GroupVersion().String(), Kind: kinds.Sandbox.Kind,
			Spec: spec, ExecImage: execImage},
		Resource: kinds.SandboxResource,
	}, "", "", nil
}

// externalSandboxKind is the sandbox kind of ss's class when it is an external one (false
// otherwise, or when the class or its kinds are gone).
func externalSandboxKind(ctx context.Context, c client.Reader, mapper meta.RESTMapper, ss *platformv1beta1.SandboxService) (
	schema.GroupVersionKind, bool, error) {
	if ss.Spec.ClassName == "" || mapper == nil {
		return schema.GroupVersionKind{}, false, nil
	}
	class := &platformv1beta1.SandboxClass{}
	if err := c.Get(ctx, client.ObjectKey{Name: ss.Spec.ClassName}, class); err != nil {
		return schema.GroupVersionKind{}, false, client.IgnoreNotFound(err)
	}
	if class.Spec.Provider != platformv1beta1.SandboxProviderExternal || class.Spec.External == nil {
		return schema.GroupVersionKind{}, false, nil
	}
	kinds, problem, err := sandboxclass.ResolveExternal(ctx, c, mapper, class.Spec.External)
	if err != nil || problem != nil {
		return schema.GroupVersionKind{}, false, err
	}
	return kinds.Sandbox, true, nil
}

// externalSandboxes lists ss's sandboxes of kind gvk.
func externalSandboxes(ctx context.Context, c client.Reader, gvk schema.GroupVersionKind, ss *platformv1beta1.SandboxService) (
	[]unstructured.Unstructured, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	if err := c.List(ctx, list, client.InNamespace(ss.Namespace), client.MatchingLabels{sandboxserver.LabelNativeSandbox: ss.Name}); err != nil {
		return nil, err
	}
	return list.Items, nil
}
