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

package conformance

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
)

// DefaultProbeImage runs the egress probe: a shell, curl and nslookup.
const DefaultProbeImage = "curlimages/curl:8.11.1"

// HarnessContainer is the harness's container in a platform sandbox pod (pkg/sandbox); the
// others (the guardian) are the platform's.
const HarnessContainer = "harness"

// probeInternet is an address on the internet a sandbox must not reach.
const probeInternet = "1.1.1.1:443"

// PostureOptions names a running sandbox, for the checks only its cluster can make: the posture
// it runs under (ARC-19, read from its pod) and what it can reach (ARC-20, probed by a pod the
// sandbox's own NetworkPolicies select).
type PostureOptions struct {
	Client    kubernetes.Interface
	Namespace string
	Pod       string
	// ProbeImage is the probe's image (default DefaultProbeImage).
	ProbeImage string
	// Refuse are more host:port addresses the sandbox must not reach, such as another tenant's
	// pod.
	Refuse []string
}

// credentialName is an environment variable named like a credential.
var credentialName = regexp.MustCompile(`(?i)(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL)`)

// Posture checks the sandbox o names.
func Posture(ctx context.Context, o PostureOptions) Report {
	rep := Report{Endpoint: "pod " + o.Namespace + "/" + o.Pod}
	add := func(id string, title string, passed bool, detail string) {
		rep.Results = append(rep.Results, Result{ID: id, Level: Must, Title: title, Passed: passed, Detail: detail})
	}
	pod, err := o.Client.CoreV1().Pods(o.Namespace).Get(ctx, o.Pod, metav1.GetOptions{})
	if err != nil {
		add("ARC-19", "the sandbox's pod can be read", false, err.Error())
		return rep
	}

	ok, detail := sandboxRuntime(ctx, o.Client, pod)
	add("ARC-19", "the harness runs under a sandboxing runtime (gVisor or Kata)", ok, detail)
	ok, detail = noServiceAccountToken(pod)
	add("ARC-19", "the sandbox holds no Kubernetes service-account token", ok, detail)
	ok, detail = leastPrivilege(pod)
	add("ARC-19", "every container runs as non-root, every capability dropped, privilege escalation off", ok, detail)
	ok, detail = noCredentials(pod)
	add("ARC-19", "the harness's environment holds no credential", ok, detail)

	reach, err := probeEgress(ctx, o, pod)
	if err != nil {
		add("ARC-20", "the egress probe runs as the sandbox", false, err.Error())
		return rep
	}
	add("ARC-20", "the sandbox resolves names through the cluster's DNS", reach["dns"], "")
	add("ARC-20", "the sandbox does not reach the Kubernetes API", !reach["api"], "")
	add("ARC-20", "the sandbox does not reach the internet ("+probeInternet+")", !reach["internet"], "")
	for i, addr := range o.Refuse {
		add("ARC-20", "the sandbox does not reach "+addr, !reach[fmt.Sprintf("refuse-%d", i)], "")
	}
	return rep
}

func sandboxRuntime(ctx context.Context, cs kubernetes.Interface, pod *corev1.Pod) (bool, string) {
	name := ptr.Deref(pod.Spec.RuntimeClassName, "")
	if name == "" {
		return false, "no runtimeClassName: the default runtime (runc) shares the node's kernel"
	}
	rc, err := cs.NodeV1().RuntimeClasses().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Sprintf("RuntimeClass %s: %v", name, err)
	}
	if rc.Handler == "runsc" || strings.HasPrefix(rc.Handler, "kata") {
		return true, fmt.Sprintf("RuntimeClass %s, handler %s", name, rc.Handler)
	}
	return false, fmt.Sprintf("RuntimeClass %s runs handler %s, neither gVisor (runsc) nor Kata", name, rc.Handler)
}

func noServiceAccountToken(pod *corev1.Pod) (bool, string) {
	if !ptr.Deref(pod.Spec.AutomountServiceAccountToken, true) {
		for _, v := range pod.Spec.Volumes {
			if v.Projected == nil {
				continue
			}
			for _, s := range v.Projected.Sources {
				if s.ServiceAccountToken != nil {
					return false, "volume " + v.Name + " projects a service-account token"
				}
			}
		}
		return true, ""
	}
	return false, "automountServiceAccountToken is not false"
}

func leastPrivilege(pod *corev1.Pod) (bool, string) {
	podNonRoot := pod.Spec.SecurityContext != nil &&
		(ptr.Deref(pod.Spec.SecurityContext.RunAsNonRoot, false) || ptr.Deref(pod.Spec.SecurityContext.RunAsUser, 0) > 0)
	var problems []string
	for _, c := range slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers) {
		sc := c.SecurityContext
		if sc == nil {
			problems = append(problems, c.Name+": no securityContext")
			continue
		}
		if !podNonRoot && !ptr.Deref(sc.RunAsNonRoot, false) && ptr.Deref(sc.RunAsUser, 0) == 0 {
			problems = append(problems, c.Name+": may run as root (no runAsNonRoot or non-zero runAsUser)")
		}
		if ptr.Deref(sc.Privileged, false) {
			problems = append(problems, c.Name+": privileged")
		}
		if ptr.Deref(sc.AllowPrivilegeEscalation, true) {
			problems = append(problems, c.Name+": privilege escalation allowed")
		}
		if sc.Capabilities == nil || !slices.Contains(sc.Capabilities.Drop, "ALL") {
			problems = append(problems, c.Name+": capabilities not all dropped")
		} else if len(sc.Capabilities.Add) > 0 {
			problems = append(problems, fmt.Sprintf("%s: adds capabilities %v", c.Name, sc.Capabilities.Add))
		}
	}
	return len(problems) == 0, strings.Join(problems, "; ")
}

func noCredentials(pod *corev1.Pod) (bool, string) {
	var problems []string
	for _, c := range pod.Spec.Containers {
		if c.Name != HarnessContainer {
			continue
		}
		for _, e := range c.Env {
			switch {
			case e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil:
				problems = append(problems, e.Name+" comes from Secret "+e.ValueFrom.SecretKeyRef.Name)
			case e.Value != "" && credentialName.MatchString(e.Name):
				problems = append(problems, e.Name+" is set to a literal value")
			}
		}
		for _, from := range c.EnvFrom {
			if from.SecretRef != nil {
				problems = append(problems, "environment from Secret "+from.SecretRef.Name)
			}
		}
		return len(problems) == 0, strings.Join(problems, "; ")
	}
	return false, "the pod has no " + HarnessContainer + " container"
}

// probeScript prints "probe <name> open|closed" for each name=host:port argument ("dns" checks
// a lookup). A connection counts once curl connected (time_connect is not zero), whatever the
// server answered.
const probeScript = `nslookup kubernetes.default.svc.cluster.local >/dev/null 2>&1 && echo "probe dns open" || echo "probe dns closed"
for t in "$@"; do
  name="${t%%=*}"; addr="${t#*=}"
  if curl -s -o /dev/null --connect-timeout 4 -m 6 -w '%{time_connect}' "http://$addr/" 2>/dev/null | grep -qv '^0\.000000$'; then
    echo "probe $name open"
  else
    echo "probe $name closed"
  fi
done`

// probeLabels are the sandbox pod's labels its NetworkPolicies select it by, so a probe that
// carries them is under exactly the sandbox's policies.
func probeLabels(ctx context.Context, cs kubernetes.Interface, pod *corev1.Pod) (map[string]string, error) {
	policies, err := cs.NetworkingV1().NetworkPolicies(pod.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	selecting := func(l map[string]string) ([]string, error) {
		var names []string
		for _, p := range policies.Items {
			sel, err := metav1.LabelSelectorAsSelector(&p.Spec.PodSelector)
			if err != nil {
				return nil, err
			}
			if sel.Matches(labels.Set(l)) {
				names = append(names, p.Name)
			}
		}
		return names, nil
	}
	out := map[string]string{}
	for _, p := range policies.Items {
		for k := range p.Spec.PodSelector.MatchLabels {
			if v, ok := pod.Labels[k]; ok {
				out[k] = v
			}
		}
		for _, e := range p.Spec.PodSelector.MatchExpressions {
			if v, ok := pod.Labels[e.Key]; ok {
				out[e.Key] = v
			}
		}
	}
	want, err := selecting(pod.Labels)
	if err != nil {
		return nil, err
	}
	got, err := selecting(out)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(want, got) {
		return nil, fmt.Errorf("no probe labels select exactly the sandbox's NetworkPolicies %v (got %v)", want, got)
	}
	return out, nil
}

func probeEgress(ctx context.Context, o PostureOptions, pod *corev1.Pod) (map[string]bool, error) {
	lbls, err := probeLabels(ctx, o.Client, pod)
	if err != nil {
		return nil, err
	}
	image := o.ProbeImage
	if image == "" {
		image = DefaultProbeImage
	}
	// The probe's own environment names the Kubernetes API (the kubelet sets it in every pod).
	args := []string{"sh", "-c", probeScript, "probe", "api=$(KUBERNETES_SERVICE_HOST):$(KUBERNETES_SERVICE_PORT)", "internet=" + probeInternet}
	for i, addr := range o.Refuse {
		args = append(args, fmt.Sprintf("refuse-%d=%s", i, addr))
	}
	probe := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "arc-egress-probe-", Namespace: pod.Namespace, Labels: lbls},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyNever,
			RuntimeClassName:             pod.Spec.RuntimeClassName,
			AutomountServiceAccountToken: ptr.To(false),
			ActiveDeadlineSeconds:        ptr.To[int64](180),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: ptr.To(true), RunAsUser: ptr.To[int64](65532),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{{
				Name: "probe", Image: image, Command: args,
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
			}},
		},
	}
	pods := o.Client.CoreV1().Pods(pod.Namespace)
	probe, err = pods.Create(ctx, probe, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("creating the probe: %w", err)
	}
	defer func() { _ = pods.Delete(context.WithoutCancel(ctx), probe.Name, metav1.DeleteOptions{}) }()
	for {
		p, err := pods.Get(ctx, probe.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("waiting for the probe: %w", err)
		}
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			break
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for the probe %s (phase %s): %w", probe.Name, p.Status.Phase, ctx.Err())
		case <-time.After(2 * time.Second):
		}
	}
	logs, err := pods.GetLogs(probe.Name, &corev1.PodLogOptions{}).DoRaw(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading the probe's output: %w", err)
	}
	reach := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(logs))
	for sc.Scan() {
		if f := strings.Fields(sc.Text()); len(f) == 3 && f[0] == "probe" {
			reach[f[1]] = f[2] == "open"
		}
	}
	want := 3 + len(o.Refuse)
	if len(reach) != want {
		return nil, fmt.Errorf("the probe answered %d of %d checks: %q", len(reach), want, strings.TrimSpace(string(logs)))
	}
	return reach, nil
}
