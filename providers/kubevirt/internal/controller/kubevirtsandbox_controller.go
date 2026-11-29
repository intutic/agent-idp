/*
Copyright 2026.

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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	kubevirtv1alpha1 "github.com/intutic/agent-idp/providers/kubevirt/api/v1alpha1"
)

// VMIGVK is KubeVirt's VirtualMachineInstance, written unstructured: KubeVirt's Go API would pin
// this module to its client-go.
var VMIGVK = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachineInstance"}

const (
	// DaemonPort is the exec daemon's port in the guest, forwarded by masquerade networking.
	DaemonPort = 9000
	// ExecDiskLabel is the volume label of the exec disk, which carries the daemon as
	// /sandbox-exec.
	ExecDiskLabel = "AGENTIDP"
	// SandboxUID is the guest user commands run as for a NonRoot sandbox.
	SandboxUID = 1000
	// LabelSandbox marks the VMI, its pod and its cloud-init Secret with the sandbox's name.
	LabelSandbox = "kubevirt.sandbox.agentidp.io/sandbox"
)

// KubeVirtSandboxReconciler runs each KubeVirtSandbox as a VirtualMachineInstance booting the
// template's disk, with this provider's exec disk and a cloud-init that starts the daemon.
type KubeVirtSandboxReconciler struct {
	client.Client
	// Reader reads the daemon's token Secret uncached: the cache holds only cloud-init Secrets.
	Reader client.Reader
	Scheme *runtime.Scheme
	// ExecDisk is the exec disk's container image (EXEC_DISK_IMAGE): a KubeVirt container disk
	// holding an ISO labelled AGENTIDP with the daemon at /sandbox-exec.
	ExecDisk string
	// EmulatedCPU (EMULATED_CPU=true) is set where KubeVirt runs arm64 guests without KVM: KubeVirt
	// admits only the host-passthrough CPU model on arm64, which QEMU's emulator (TCG) cannot give,
	// so each VMI gets KubeVirt's hook sidecar, whose script asks libvirt for QEMU's max model
	// instead when the domain is defined. Needs KubeVirt's Sidecar feature gate.
	EmulatedCPU bool
}

// HookSidecarsAnnotation is KubeVirt's annotation naming a VMI's hook sidecars.
const HookSidecarsAnnotation = "hooks.kubevirt.io/hookSidecars"

// emulatedCPUScript is the onDefineDomain hook KubeVirt's sidecar shim runs with
// --vmi <json> --domain <xml>: it prints the domain with a host-passthrough CPU made QEMU's max
// model (on arm64 TCG emulates every feature of max; host-passthrough needs KVM).
const emulatedCPUScript = `#!/bin/sh
printf '%s' "$4" | sed \
  -e 's|<cpu mode="host-passthrough"[^>]*/>|<cpu mode="custom" match="exact"><model fallback="allow">max</model></cpu>|' \
  -e 's|<cpu mode="host-passthrough"[^>]*>|<cpu mode="custom" match="exact"><model fallback="allow">max</model>|'
`

// cpuHookName is the sandbox's ConfigMap carrying emulatedCPUScript (a sidecar's script must be in
// its VMI's namespace).
func cpuHookName(sb *kubevirtv1alpha1.KubeVirtSandbox) string { return sb.Name + "-cpu-hook" }

// ensureCPUHook writes the sandbox's emulated-CPU hook script.
func (r *KubeVirtSandboxReconciler) ensureCPUHook(ctx context.Context, sb *kubevirtv1alpha1.KubeVirtSandbox) error {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: cpuHookName(sb), Namespace: sb.Namespace,
		Labels: map[string]string{LabelSandbox: sb.Name}}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, cm, func() error {
		cm.Data = map[string]string{"onDefineDomain.sh": emulatedCPUScript}
		return controllerutil.SetControllerReference(sb, cm, r.Scheme)
	})
	return err
}

// +kubebuilder:rbac:groups=kubevirt.sandbox.agentidp.io,resources=kubevirtsandboxes,verbs=get;list;watch
// +kubebuilder:rbac:groups=kubevirt.sandbox.agentidp.io,resources=kubevirtsandboxes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=kubevirt.sandbox.agentidp.io,resources=kubevirtsandboxes/finalizers,verbs=update
// +kubebuilder:rbac:groups=kubevirt.io,resources=virtualmachineinstances,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update

// Reconcile runs the sandbox's VMI and reports the contract's status. The VMI and its cloud-init
// Secret are owned by the sandbox, so deleting it removes them.
func (r *KubeVirtSandboxReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	sb := &kubevirtv1alpha1.KubeVirtSandbox{}
	if err := r.Get(ctx, req.NamespacedName, sb); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !sb.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	if sb.Spec.Sandbox.Image != "" {
		return ctrl.Result{}, r.setStatus(ctx, sb, kubevirtv1alpha1.KubeVirtSandboxStatus{
			FailureMessage: "a KubeVirt sandbox boots its template's disk, not an image: " + sb.Spec.Sandbox.Image + " was asked for"})
	}
	token := &corev1.Secret{}
	if err := r.Reader.Get(ctx, client.ObjectKey{Namespace: sb.Namespace, Name: sb.Spec.Sandbox.TokenSecretName}, token); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, r.setStatus(ctx, sb, kubevirtv1alpha1.KubeVirtSandboxStatus{
				Phase: "Pending"})
		}
		return ctrl.Result{}, err
	}
	if err := r.ensureCloudInit(ctx, sb, strings.TrimSpace(string(token.Data["token"]))); err != nil {
		return ctrl.Result{}, err
	}
	if r.EmulatedCPU {
		if err := r.ensureCPUHook(ctx, sb); err != nil {
			return ctrl.Result{}, err
		}
	}
	vmi := &unstructured.Unstructured{}
	vmi.SetGroupVersionKind(VMIGVK)
	err := r.Get(ctx, client.ObjectKeyFromObject(sb), vmi)
	if apierrors.IsNotFound(err) {
		if vmi, err = r.buildVMI(sb); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Create(ctx, vmi); err != nil && !apierrors.IsAlreadyExists(err) {
			return ctrl.Result{}, fmt.Errorf("creating VirtualMachineInstance %s: %w", sb.Name, err)
		}
		return ctrl.Result{}, r.setStatus(ctx, sb, kubevirtv1alpha1.KubeVirtSandboxStatus{Phase: "Pending"})
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, r.setStatus(ctx, sb, vmiStatus(vmi))
}

// vmiStatus is the contract's status from the VMI: ready once it runs with an address on the pod
// network, the daemon then starting in the guest (the platform's server waits for it to answer).
func vmiStatus(vmi *unstructured.Unstructured) kubevirtv1alpha1.KubeVirtSandboxStatus {
	phase, _, _ := unstructured.NestedString(vmi.Object, "status", "phase")
	st := kubevirtv1alpha1.KubeVirtSandboxStatus{Phase: phase}
	if phase == "Failed" || phase == "Succeeded" {
		st.FailureMessage = "the virtual machine stopped (" + phase + ")"
		conds, _, _ := unstructured.NestedSlice(vmi.Object, "status", "conditions")
		for _, c := range conds {
			if m, ok := c.(map[string]any); ok && m["message"] != nil && m["message"] != "" {
				st.FailureMessage += ": " + fmt.Sprint(m["message"])
				break
			}
		}
		return st
	}
	if phase != "Running" {
		return st
	}
	ifaces, _, _ := unstructured.NestedSlice(vmi.Object, "status", "interfaces")
	for _, i := range ifaces {
		if m, ok := i.(map[string]any); ok {
			if ip, _ := m["ipAddress"].(string); ip != "" {
				st.Ready, st.Address = true, net.JoinHostPort(ip, strconv.Itoa(DaemonPort))
				break
			}
		}
	}
	return st
}

func (r *KubeVirtSandboxReconciler) setStatus(ctx context.Context, sb *kubevirtv1alpha1.KubeVirtSandbox, st kubevirtv1alpha1.KubeVirtSandboxStatus) error {
	if sb.Status == st {
		return nil
	}
	sb.Status = st
	return client.IgnoreNotFound(r.Status().Update(ctx, sb))
}

// cloudInitName is the sandbox's cloud-init Secret.
func cloudInitName(sb *kubevirtv1alpha1.KubeVirtSandbox) string { return sb.Name + "-cloudinit" }

// ensureCloudInit writes the sandbox's cloud-init user data: the token, the daemon's unit, and the
// commands that install the daemon from the exec disk and start it.
func (r *KubeVirtSandboxReconciler) ensureCloudInit(ctx context.Context, sb *kubevirtv1alpha1.KubeVirtSandbox, token string) error {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: cloudInitName(sb), Namespace: sb.Namespace,
		Labels: map[string]string{LabelSandbox: sb.Name}}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, secret, func() error {
		secret.Data = map[string][]byte{"userdata": []byte(UserData(sb.Spec.Sandbox, token))}
		return controllerutil.SetControllerReference(sb, secret, r.Scheme)
	})
	return err
}

// UserData is the guest's cloud-config: the token, the daemon's systemd unit (as root for Root,
// else dropping to uid 1000 for each command), and the commands installing the daemon from the
// exec disk. Hardened against the caller's environment:
//   - users: [] keeps cloud-init from making the image's default user (Ubuntu's, uid 1000, with
//     passwordless sudo), so uid 1000 is the plain sandbox user useradd makes;
//   - the platform's daemon settings come after the caller's variables (systemd: the last
//     assignment wins), and every byte outside printable ASCII is a \xNN escape;
//   - both files are written base64-encoded, so no value can change the cloud-config around them.
//
// The platform's sandbox server also refuses SANDBOX_EXEC_* names and control characters.
func UserData(req kubevirtv1alpha1.SandboxRequest, token string) string {
	var unit strings.Builder
	unit.WriteString("[Unit]\nDescription=Agent-IDP exec daemon\nAfter=network-online.target\n[Service]\n")
	for _, k := range slices.Sorted(maps.Keys(req.Env)) {
		if strings.HasPrefix(k, "SANDBOX_EXEC_") {
			continue
		}
		fmt.Fprintf(&unit, "Environment=%s\n", systemdQuote(k+"="+req.Env[k]))
	}
	settings := []string{"SANDBOX_EXEC_TOKEN_FILE=/etc/agentidp/token", "SANDBOX_EXEC_WORKDIR=/workspace",
		fmt.Sprintf("SANDBOX_EXEC_PORT=%d", DaemonPort)}
	if req.User != "Root" {
		settings = append(settings, fmt.Sprintf("SANDBOX_EXEC_RUN_AS=%d", SandboxUID))
	}
	for _, e := range settings {
		fmt.Fprintf(&unit, "Environment=%s\n", systemdQuote(e))
	}
	unit.WriteString("ExecStart=/usr/local/bin/sandbox-exec serve\nRestart=always\n[Install]\nWantedBy=multi-user.target\n")
	b64 := base64.StdEncoding.EncodeToString
	return fmt.Sprintf(`#cloud-config
users: []
write_files:
- path: /etc/agentidp/token
  permissions: '0400'
  encoding: b64
  content: %s
- path: /etc/systemd/system/agentidp-exec.service
  encoding: b64
  content: %s
runcmd:
- [sh, -c, 'id -u %[3]d >/dev/null 2>&1 || useradd -m -u %[3]d -s /bin/sh sandbox']
- [sh, -c, 'mkdir -p /mnt/agentidp && mount -o ro LABEL=%[4]s /mnt/agentidp && install -m 0755 /mnt/agentidp/sandbox-exec /usr/local/bin/sandbox-exec']
- [systemctl, daemon-reload]
- [systemctl, enable, --now, agentidp-exec.service]
`, b64([]byte(token)), b64([]byte(unit.String())), SandboxUID, ExecDiskLabel)
}

// systemdQuote quotes one Environment= assignment: backslash, quote and percent escaped, and every
// byte outside printable ASCII written as \xNN, which systemd unescapes.
func systemdQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' || c == '"':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c == '%':
			b.WriteString("%%")
		case c < 0x20 || c >= 0x7f:
			fmt.Fprintf(&b, "\\x%02x", c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// buildVMI is the sandbox's VirtualMachineInstance: the template's disk, the exec disk and the
// cloud-init disk, masquerade networking on the pod network (so the guest is reached at the
// virt-launcher pod's IP, which the service's NetworkPolicies govern), and the platform's labels on
// the pod. No readiness probe: the kubelet would probe from the node, and the service's policy
// admits only its server to the daemon, so a CNI that applies it to host traffic would keep the
// VMI from ever being Ready. The server checks the daemon itself (the contract's status.ready).
func (r *KubeVirtSandboxReconciler) buildVMI(sb *kubevirtv1alpha1.KubeVirtSandbox) (*unstructured.Unstructured, error) {
	cpu, memory := sb.Spec.CPU, resource.MustParse("1Gi")
	if cpu < 1 {
		cpu = 1
	}
	if sb.Spec.Memory != nil {
		memory = *sb.Spec.Memory
	}
	if res := sb.Spec.Sandbox.Resources; res != nil {
		if q, ok := res.Limits[corev1.ResourceMemory]; ok {
			memory = q
		}
		if q, ok := res.Limits[corev1.ResourceCPU]; ok {
			cpu = max(1, int32((q.MilliValue()+999)/1000))
		}
	}
	labels := map[string]any{LabelSandbox: sb.Name}
	for k, v := range sb.Spec.Sandbox.PodLabels {
		labels[k] = v
	}
	const name = "name"
	disk := func(n, bus string) map[string]any {
		return map[string]any{name: n, "disk": map[string]any{"bus": bus}}
	}
	vmi := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"labels": labels},
		"spec": map[string]any{
			"terminationGracePeriodSeconds": int64(0),
			"domain": map[string]any{
				"cpu":       map[string]any{"cores": int64(cpu)},
				"resources": map[string]any{"requests": map[string]any{"memory": memory.String()}},
				"devices": map[string]any{
					"disks": []any{disk("root", "virtio"),
						// SCSI, not SATA: KubeVirt on arm64 takes virtio and scsi buses only.
						map[string]any{name: "exec", "cdrom": map[string]any{"bus": "scsi", "readonly": true}},
						disk("cloudinit", "virtio")},
					"interfaces": []any{map[string]any{name: "default", "masquerade": map[string]any{}}},
				},
			},
			"networks": []any{map[string]any{name: "default", "pod": map[string]any{}}},
			"volumes": []any{
				map[string]any{name: "root", "containerDisk": map[string]any{"image": sb.Spec.ContainerDisk}},
				map[string]any{name: "exec", "containerDisk": map[string]any{"image": r.ExecDisk}},
				map[string]any{name: "cloudinit", "cloudInitNoCloud": map[string]any{
					"secretRef": map[string]any{"name": cloudInitName(sb)}}},
			},
		},
	}}
	vmi.SetGroupVersionKind(VMIGVK)
	vmi.SetNamespace(sb.Namespace)
	vmi.SetName(sb.Name)
	if r.EmulatedCPU {
		hooks, err := json.Marshal([]map[string]any{{"args": []string{"--version", "v1alpha2"},
			"configMap": map[string]any{"name": cpuHookName(sb), "key": "onDefineDomain.sh", "hookPath": "/usr/bin/onDefineDomain"}}})
		if err != nil {
			return nil, err
		}
		vmi.SetAnnotations(map[string]string{HookSidecarsAnnotation: string(hooks)})
	}
	if err := controllerutil.SetControllerReference(sb, vmi, r.Scheme); err != nil {
		return nil, err
	}
	return vmi, nil
}

// SetupWithManager sets up the controller with the Manager: it watches the VMIs and cloud-init
// Secrets it owns.
func (r *KubeVirtSandboxReconciler) SetupWithManager(mgr ctrl.Manager) error {
	vmi := &unstructured.Unstructured{}
	vmi.SetGroupVersionKind(VMIGVK)
	return ctrl.NewControllerManagedBy(mgr).
		For(&kubevirtv1alpha1.KubeVirtSandbox{}).
		Owns(vmi).
		Owns(&corev1.Secret{}).
		Owns(&corev1.ConfigMap{}).
		Named("kubevirtsandbox").
		Complete(r)
}
