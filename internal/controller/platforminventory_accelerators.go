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
	"cmp"
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/backends/hardware"
)

const (
	// kaiReservationNamespace is where KAI Scheduler holds each GPU it shares with a pod of its own.
	kaiReservationNamespace = "kai-resource-reservation"
	// maxInventoryAccelerators is what the PlatformInventory schema admits.
	maxInventoryAccelerators = 32
)

// accelerators reads what the accelerator inventory is made of, past the cache: a cached read would
// start watching every node and pod.
func (r *PlatformInventoryReconciler) accelerators(ctx context.Context) ([]platformv1beta1.InventoryAccelerator, error) {
	var nodes corev1.NodeList
	if err := r.Reader.List(ctx, &nodes); err != nil {
		return nil, fmt.Errorf("listing Nodes: %w", err)
	}
	var gpuNodes []corev1.Node
	var pods []corev1.Pod
	for _, n := range nodes.Items {
		if gpusIn(n.Status.Allocatable) == 0 {
			continue
		}
		var on corev1.PodList
		if err := r.Reader.List(ctx, &on, client.MatchingFields{"spec.nodeName": n.Name}); err != nil {
			return nil, fmt.Errorf("listing the Pods on Node %s: %w", n.Name, err)
		}
		gpuNodes, pods = append(gpuNodes, n), append(pods, on.Items...)
	}
	var resourceSlices resourcev1.ResourceSliceList
	if err := r.Reader.List(ctx, &resourceSlices); meta.IsNoMatchError(err) {
		return inventoryAccelerators(gpuNodes, pods, nil, nil), nil // no DRA before Kubernetes 1.34
	} else if err != nil {
		return nil, fmt.Errorf("listing ResourceSlices: %w", err)
	}
	var claims resourcev1.ResourceClaimList
	if len(resourceSlices.Items) > 0 {
		if err := r.Reader.List(ctx, &claims); err != nil {
			return nil, fmt.Errorf("listing ResourceClaims: %w", err)
		}
	}
	return inventoryAccelerators(gpuNodes, pods, resourceSlices.Items, claims.Items), nil
}

// inventoryAccelerators counts the GPUs of nodes and of the DRA driver's resourceSlices, and those that
// pods and claims have asked for.
// shortcut: nvidia.com/gpu and whole DRA GPUs only, the two ways the platform asks for one; count MIG's own resource names when a pool can use them
func inventoryAccelerators(nodes []corev1.Node, pods []corev1.Pod, resourceSlices []resourcev1.ResourceSlice,
	claims []resourcev1.ResourceClaim) []platformv1beta1.InventoryAccelerator {
	type key struct {
		class     string
		mechanism platformv1beta1.AcceleratorMechanism
		sharing   string
	}
	found := map[key]*platformv1beta1.InventoryAccelerator{}
	at := func(k key) *platformv1beta1.InventoryAccelerator {
		if found[k] == nil {
			found[k] = &platformv1beta1.InventoryAccelerator{Class: k.class, Mechanism: k.mechanism, Sharing: k.sharing}
		}
		return found[k]
	}

	requested, reserved := map[string]int64{}, map[string]int64{}
	for i := range pods {
		p := &pods[i]
		switch {
		case p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed:
		case p.Namespace == kaiReservationNamespace:
			reserved[p.Spec.NodeName] += gpusOf(p)
		default:
			requested[p.Spec.NodeName] += gpusOf(p)
		}
	}
	for i := range nodes {
		n := &nodes[i]
		class, sharing := hardware.OfNode(n.Labels)
		allocatable := gpusIn(n.Status.Allocatable)
		// A GPU that KAI shares is taken as far as the device plugin knows.
		if held := reserved[n.Name]; held > 0 {
			a := at(key{class, platformv1beta1.AcceleratorKAI, hardware.FractionalKAI})
			a.Nodes, a.Allocatable, a.Requested = a.Nodes+1, a.Allocatable+held, a.Requested+held
			allocatable -= held
		}
		if allocatable > 0 {
			a := at(key{class, platformv1beta1.AcceleratorDevicePlugin, sharing})
			a.Nodes, a.Allocatable, a.Requested = a.Nodes+1, a.Allocatable+allocatable, a.Requested+requested[n.Name]
		}
	}

	// A pool's slices of an older generation are left over until the driver deletes them.
	newest := map[string]int64{}
	for i := range resourceSlices {
		pool := resourceSlices[i].Spec.Pool
		newest[pool.Name] = max(newest[pool.Name], pool.Generation)
	}
	type device struct{ pool, name string }
	classes := map[device]key{}
	hosts := map[key]map[string]bool{}
	for i := range resourceSlices {
		s := &resourceSlices[i].Spec // the driver is called what its DeviceClass is
		if s.Driver != hardware.DRADeviceClass || s.Pool.Generation != newest[s.Pool.Name] {
			continue
		}
		for _, d := range s.Devices {
			if t := d.Attributes["type"].StringValue; t != nil && *t != "gpu" {
				continue
			}
			class := string(hardware.GPUResourceName)
			if product := d.Attributes["productName"].StringValue; product != nil {
				class = hardware.Class(*product)
			}
			k := key{class, platformv1beta1.AcceleratorDRA, "none"}
			classes[device{s.Pool.Name, d.Name}] = k
			at(k).Allocatable++
			if s.NodeName != nil {
				if hosts[k] == nil {
					hosts[k] = map[string]bool{}
				}
				hosts[k][*s.NodeName] = true
				at(k).Nodes = int32(len(hosts[k])) //nolint:gosec // a cluster's nodes
			}
		}
	}
	for i := range claims {
		if claims[i].Status.Allocation == nil {
			continue
		}
		for _, d := range claims[i].Status.Allocation.Devices.Results {
			id := device{d.Pool, d.Device}
			// Several claims can hold one device, and an admin's claim takes none.
			if k, ok := classes[id]; ok && d.Driver == hardware.DRADeviceClass && (d.AdminAccess == nil || !*d.AdminAccess) {
				at(k).Requested++
				delete(classes, id)
			}
		}
	}

	out := make([]platformv1beta1.InventoryAccelerator, 0, len(found))
	for _, a := range found {
		out = append(out, *a)
	}
	slices.SortFunc(out, func(a, b platformv1beta1.InventoryAccelerator) int {
		return cmp.Or(cmp.Compare(a.Class, b.Class), cmp.Compare(a.Mechanism, b.Mechanism), cmp.Compare(a.Sharing, b.Sharing))
	})
	return out[:min(len(out), maxInventoryAccelerators)]
}

func gpusIn(list corev1.ResourceList) int64 {
	q := list[hardware.GPUResourceName]
	return q.Value()
}

// gpusOf is how many GPUs p holds: init containers run before the others, except sidecars.
func gpusOf(p *corev1.Pod) int64 {
	var together, before int64
	for i := range p.Spec.Containers {
		together += gpusIn(p.Spec.Containers[i].Resources.Requests)
	}
	for i := range p.Spec.InitContainers {
		c := &p.Spec.InitContainers[i]
		if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			together += gpusIn(c.Resources.Requests)
		} else {
			before = max(before, gpusIn(c.Resources.Requests))
		}
	}
	return max(together, before)
}
