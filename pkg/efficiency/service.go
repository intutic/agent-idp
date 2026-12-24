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
	"math"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/intutic/agent-idp/api/v1beta1"
)

const (
	// sizeTolerance is how far from its request a need must be to be worth a finding.
	sizeTolerance = 0.30
	// Recommendations round up to these steps, so that they hold still from cycle to cycle.
	cpuStep = 0.05     // cores
	memStep = 64 << 20 // bytes
)

// sized is one resource of a sandbox whose need is far from its request.
type sized struct {
	name, label               string
	request, used, recommends string
	usedName                  string
	hourly                    Sample
	cut                       float64 // share of the request that would be given back
}

// ServiceFindings judges one sandbox service's requests. The second result is why they could not
// be judged, empty when they could.
func ServiceFindings(o ServiceObservation, w Windows) ([]v1beta1.EfficiencyFinding, string) {
	return sizeFindings(o, w, `{"spec":{"resources":%s}}`)
}

// sizeFindings judges requests, which stand at patch's %s in the target.
func sizeFindings(o ServiceObservation, w Windows, patch string) ([]v1beta1.EfficiencyFinding, string) {
	if o.ReadyFor < w.Sizing {
		return nil, v1beta1.ReasonWindowNotElapsed
	}
	// A running container cannot peak at no memory: a runtime such as gVisor, which runs containers
	// outside their own cgroups, leaves their series at zero.
	if o.MemPeak.Value <= 0 {
		o.MemPeak = Sample{}
	}
	if !o.CPUP95.Known && !o.MemPeak.Known {
		return nil, v1beta1.ReasonNoUtilizationSource
	}
	var over, under []sized
	judge := func(s sized, request resource.Quantity, use Sample, step float64, format func(float64) string) {
		have := request.AsApproximateFloat64()
		if !use.Known || have <= 0 {
			return
		}
		need := use.Value * w.Headroom
		// The epsilon keeps a product like 0.25 × 1.2, just above 0.3 in floating point, on its step.
		round := max(1, math.Ceil(need/step-1e-6)) * step
		s.request, s.used, s.recommends = request.String(), format(use.Value), format(round)
		switch {
		case need < have*(1-sizeTolerance) && round < have:
			s.cut = 1 - round/have
			over = append(over, s)
		case need > have*(1+sizeTolerance):
			under = append(under, s)
		}
	}
	judge(sized{name: "cpu", label: "CPU", usedName: "cpuP95", hourly: o.Cost.CPU}, o.CPURequest, o.CPUP95, cpuStep, cores)
	judge(sized{name: "memory", label: "memory", usedName: "memoryPeak", hourly: o.Cost.RAM}, o.MemRequest, o.MemPeak, memStep, mebibytes)

	var found []v1beta1.EfficiencyFinding
	if len(over) > 0 {
		f := resize(v1beta1.FindingOversizedRequests, over, w, "Far less is used than requested", "Lower the requests to the recommended sizes.", patch)
		hourly := Sample{}
		for _, s := range over {
			if s.hourly.Known {
				hourly = Known(hourly.Value + s.hourly.Value*s.cut)
			}
		}
		f.MonthlySavings = saving(hourly, 1)
		found = append(found, *f)
	}
	if len(under) > 0 {
		f := resize(v1beta1.FindingUndersizedRequests, under, w, "More is used than requested", "Raise the requests, and any lower limit; this costs more.", patch)
		f.Evidence = append(f.Evidence, evidence("costIncrease", "true")...)
		found = append(found, *f)
	}
	return found, ""
}

func resize(kind v1beta1.EfficiencyFindingType, all []sized, w Windows, seen, do, patch string) *v1beta1.EfficiencyFinding {
	f := finding(kind, v1beta1.ConfidenceHigh, w.Sizing)
	said, requests := make([]string, 0, len(all)), make([]string, 0, len(all))
	for _, s := range all {
		said = append(said, fmt.Sprintf("%s %s of %s", s.label, s.used, s.request))
		requests = append(requests, fmt.Sprintf("%q:%q", s.name, s.recommends))
		f.Evidence = append(f.Evidence, evidence(s.name+"Request", s.request, s.usedName, s.used, s.name+"Recommended", s.recommends)...)
	}
	f.Summary = fmt.Sprintf("%s in %s: %s. %s", seen, Hours(w.Sizing), strings.Join(said, ", "), do)
	f.Patch = fmt.Sprintf(patch, `{"requests":{`+strings.Join(requests, ",")+`}}`)
	return f
}

func cores(v float64) string { return fmt.Sprintf("%dm", int64(math.Round(v*1000))) }

func mebibytes(v float64) string { return fmt.Sprintf("%dMi", int64(math.Ceil(v/(1<<20)))) }
