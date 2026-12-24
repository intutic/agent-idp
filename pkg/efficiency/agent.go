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
	"cmp"
	"fmt"
	"math"
	"strconv"

	"github.com/intutic/agent-idp/api/v1beta1"
)

const (
	// idleShare is the share of its running time a sandbox must spend idle to be worth a finding.
	idleShare = 0.70
	// idleTTLSeconds is the idle timeout recommended to an agent whose sandboxes mostly idle.
	idleTTLSeconds = 900
	// coldShare is the share of claims that must miss the warm pool for it to count as too small.
	coldShare = 0.10
)

// AgentFindings judges one agent's sandboxes. The second result is why they could not be judged,
// empty when they could.
func AgentFindings(o AgentObservation, w Windows) ([]v1beta1.EfficiencyFinding, string) {
	if o.ReadyFor < w.Sizing {
		return nil, v1beta1.ReasonWindowNotElapsed
	}
	reason := ""
	var found []v1beta1.EfficiencyFinding
	if !o.RunningHours.Known || !o.ActiveHours.Known {
		reason = v1beta1.ReasonNoUtilizationSource
	} else if f := idleSandboxTime(o, w); f != nil {
		found = append(found, *f)
	}
	if !o.Size.CPURequest.IsZero() || !o.Size.MemRequest.IsZero() {
		sizes, unmeasured := sizeFindings(o.Size, w, `{"spec":{"sandbox":{"resources":%s}}}`)
		found, reason = append(found, sizes...), cmp.Or(reason, unmeasured)
	}
	if f := warmPoolSize(o, w); f != nil {
		found = append(found, *f)
	}
	if o.WarmReplicas > 0 && o.SessionsSeen.Known && o.SessionsSeen.Value == 0 {
		f := finding(v1beta1.FindingIdleWarmPool, v1beta1.ConfidenceMedium, w.Sizing)
		f.Summary = fmt.Sprintf("No session in %s with warmReplicas at %d. Set it to 0; the first session then waits for a sandbox to start.",
			Hours(w.Sizing), o.WarmReplicas)
		f.Evidence = evidence("sessionsSeen", "0", "warmReplicas", number(o.WarmReplicas))
		f.Patch = `{"spec":{"sandbox":{"warmReplicas":0}}}`
		found = append(found, *f)
	}
	return found, reason
}

// warmPoolSize compares the pool with the most sandboxes claimed in any five minutes, in which a
// replacement has long started.
func warmPoolSize(o AgentObservation, w Windows) *v1beta1.EfficiencyFinding {
	if o.WarmReplicas < 1 || !o.ClaimPeak.Known || o.ClaimPeak.Value <= 0 {
		return nil
	}
	peak := int32(math.Ceil(o.ClaimPeak.Value - 1e-6))
	kind, n := v1beta1.FindingOversizedWarmPool, peak
	short := o.ColdShare.Known && o.ColdShare.Value > coldShare
	if short {
		// At most doubled: a gap in the metrics makes a burst look larger than it was.
		kind, n = v1beta1.FindingUndersizedWarmPool, min(max(peak, o.WarmReplicas+1), 2*o.WarmReplicas)
	} else if peak >= o.WarmReplicas {
		return nil
	}
	f := finding(kind, v1beta1.ConfidenceMedium, w.Sizing)
	f.Evidence = evidence("claimsInFiveMinutes", number(peak), "warmReplicas", number(o.WarmReplicas), "recommendedWarmReplicas", number(n))
	f.Patch = fmt.Sprintf(`{"spec":{"sandbox":{"warmReplicas":%d}}}`, n)
	if short {
		f.Evidence = append(f.Evidence, evidence("coldShare", Pct(o.ColdShare.Value), "costIncrease", "true")...)
		f.Summary = fmt.Sprintf("%s of the sandboxes claimed in %s found the warm pool empty and had to start. Raise warmReplicas from %d to %d; this costs more.",
			Pct(o.ColdShare.Value), Hours(w.Sizing), o.WarmReplicas, n)
		return f
	}
	f.Summary = fmt.Sprintf("At most %d sandboxes were claimed in any five minutes of %s. Lower warmReplicas from %d to %d.",
		peak, Hours(w.Sizing), o.WarmReplicas, n)
	return f
}

func idleSandboxTime(o AgentObservation, w Windows) *v1beta1.EfficiencyFinding {
	running := o.RunningHours.Value
	if running <= 0 || running < w.Sizing.Hours()/7 || (o.TTLSeconds <= idleTTLSeconds && !o.RestartsOnIdle) {
		return nil
	}
	idle := 1 - o.ActiveHours.Value/running
	if idle < idleShare {
		return nil
	}
	f := finding(v1beta1.FindingIdleSandboxTime, v1beta1.ConfidenceHigh, w.Sizing)
	f.Evidence = evidence("runningHours", hours(running), "activeHours", hours(o.ActiveHours.Value),
		"idleShare", Pct(idle), "ttlSeconds", number(o.TTLSeconds))
	if o.RestartsOnIdle {
		ttl := min(o.TTLSeconds, idleTTLSeconds)
		f.Summary = fmt.Sprintf("The sandbox was idle for %s of the %sh it ran in %s, and its idle timeout only restarts it. "+
			"Set hibernation to Suspend: it then stops until the next request, which waits for it to start.",
			Pct(idle), hours(running), Hours(w.Sizing))
		f.Patch = fmt.Sprintf(`{"spec":{"sandbox":{"hibernation":"Suspend","ttlSeconds":%d}}}`, ttl)
		// Each active stretch of five minutes keeps it up for at most one timeout more.
		if share := 1 - (1-idle)*(1+float64(ttl)/300); share > 0 {
			f.MonthlySavings = saving(o.Cost.Total, share)
		}
		return f
	}
	f.Summary = fmt.Sprintf("Sandboxes were idle for %s of the %sh they ran in %s. Lower ttlSeconds from %d to %d so that they stop sooner.",
		Pct(idle), hours(running), Hours(w.Sizing), o.TTLSeconds, idleTTLSeconds)
	f.Patch = fmt.Sprintf(`{"spec":{"sandbox":{"ttlSeconds":%d}}}`, idleTTLSeconds)
	f.MonthlySavings = saving(o.Cost.Total, idle*(1-float64(idleTTLSeconds)/float64(o.TTLSeconds)))
	return f
}

// hours formats a metered number of hours to one decimal.
func hours(v float64) string { return strconv.FormatFloat(v, 'f', 1, 64) }
