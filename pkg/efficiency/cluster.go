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

package efficiency

import (
	"fmt"
	"strconv"

	"github.com/intutic/agent-idp/api/v1beta1"
)

// AcceleratorFindings judges one accelerator class of the cluster.
func AcceleratorFindings(o AcceleratorObservation, w Windows) []v1beta1.EfficiencyFinding {
	spare := o.Allocatable - o.Requested
	if spare <= 0 || o.IdleFor < w.Idle {
		return nil
	}
	f := finding(v1beta1.FindingIdleAcceleratorCapacity, v1beta1.ConfidenceHigh, w.Idle)
	f.Summary = fmt.Sprintf("%d of %d %s accelerators have been requested by nothing for %s. Remove a node, or let the node pool scale down.",
		spare, o.Allocatable, o.Class, Hours(o.IdleFor))
	f.Evidence = evidence("class", o.Class, "allocatable", strconv.FormatInt(o.Allocatable, 10),
		"requested", strconv.FormatInt(o.Requested, 10), "idleFor", Hours(o.IdleFor))
	f.MonthlySavings = saving(o.IdleGPUCost, 1)
	return []v1beta1.EfficiencyFinding{*f}
}

// RuntimeClassFindings judges a RuntimeClass that sandboxes run under.
func RuntimeClassFindings(o RuntimeClassObservation, w Windows) []v1beta1.EfficiencyFinding {
	if o.HasOverhead || o.Unaccounted < w.Idle {
		return nil
	}
	f := finding(v1beta1.FindingMissingRuntimeOverhead, v1beta1.ConfidenceHigh, w.Idle)
	f.Evidence = evidence("runtimeClass", o.Name)
	measured := ""
	if o.MeasuredBytes.Known {
		measured = " (" + mebibytes(o.MeasuredBytes.Value) + " measured)"
		f.Evidence = append(f.Evidence, evidence("measuredPerPod", mebibytes(o.MeasuredBytes.Value))...)
	}
	f.Summary = fmt.Sprintf("RuntimeClass %s declares no overhead, so the scheduler ignores what the sandbox uses in each pod%s. Set overhead.podFixed on it.",
		o.Name, measured)
	return []v1beta1.EfficiencyFinding{*f}
}

// FleetClusterFindings judges one member cluster's use.
func FleetClusterFindings(o FleetClusterObservation, w Windows) []v1beta1.EfficiencyFinding {
	if o.PlacedAgents > 0 || o.EmptyFor < w.Sizing {
		return nil
	}
	f := finding(v1beta1.FindingIdleCluster, v1beta1.ConfidenceHigh, w.Sizing)
	f.Summary = fmt.Sprintf("No agent has been placed on this cluster for %s. Remove it from the fleet or place agents on it.", Hours(o.EmptyFor))
	f.Evidence = evidence("placedAgents", "0", "emptyFor", Hours(o.EmptyFor))
	return []v1beta1.EfficiencyFinding{*f}
}
