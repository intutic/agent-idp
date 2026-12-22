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

const (
	// idleShare is the share of its running time a sandbox must spend idle to be worth a finding.
	idleShare = 0.70
	// idleTTLSeconds is the idle timeout recommended to an agent whose sandboxes mostly idle.
	idleTTLSeconds = 900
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
