#!/usr/bin/env bash
# Kata Containers in a kind cluster whose host has /dev/kvm (the GCE KVM lane): kata-deploy, pinned,
# with every shim working, QEMU ones included (M58; a kind node is a container, unlike the nodes
# kata-deploy is made for). Run on the kind host, with KUBECONFIG pointing at the cluster:
#
#   KUBECONFIG=~/kind.yaml hack/kind/install-kata.sh
#
#   KIND_CLUSTER=agentidp   the cluster
#   KATA_SHM_SIZE=16g       each node's /dev/shm (see below)
#
# Three things a kind node lacks, each found on the GCE KVM lane:
# - vhost_vsock and vhost_net on the host: QEMU talks to the guest's agent over vhost-vsock. A node
#   copies the host's /dev when it starts, so they are loaded before anything else.
# - /dev/shm room: with virtio-fs, QEMU backs all guest memory with a file in /dev/shm, and Docker
#   gives a kind node 64 MiB of it; the guest faults past that and its agent never answers (kata-qemu
#   "timed out" on vsock, kata-containers#5692). Remounted at KATA_SHM_SIZE (Cloud Hypervisor backs
#   memory with memfd, which is why only it ran before).
# - D-Bus: kind's containerd uses systemd cgroups, so kata-qemu-runtime-rs puts the VM's cgroup in
#   systemd over the system bus, which a kind node does not run ("systemd dbus error ... No such
#   file or directory"). dbus is installed and started in each node; systemd joins the bus itself.
# The remount and dbus do not survive a node container's restart: rerun this script after one.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
source "${ROOT_DIR}/hack/versions.env"
CLUSTER="${KIND_CLUSTER:-agentidp}"
SHM_SIZE="${KATA_SHM_SIZE:-16g}"
: "${KUBECONFIG:?point KUBECONFIG at the kind cluster}"
[ "$(kubectl config current-context)" = "kind-${CLUSTER}" ] || { echo "KUBECONFIG's context is not kind-${CLUSTER}" >&2; exit 1; }

sudo modprobe vhost_vsock
sudo modprobe vhost_net
for dev in /dev/kvm /dev/vhost-vsock /dev/vhost-net; do
  [ -c "${dev}" ] || { echo "the host has no ${dev}: Kata needs KVM (a nested-virtualization VM or bare metal)" >&2; exit 1; }
done
for node in $(kind get nodes --name "${CLUSTER}"); do
  for dev in /dev/kvm /dev/vhost-vsock /dev/vhost-net; do
    docker exec "${node}" test -c "${dev}" || { echo "${node} has no ${dev}: it started before the module was loaded; recreate the cluster" >&2; exit 1; }
  done
  docker exec "${node}" mount -o "remount,size=${SHM_SIZE}" /dev/shm
  docker exec "${node}" sh -c 'command -v dbus-daemon >/dev/null || { apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq dbus >/dev/null; }
    systemctl start dbus && test -S /run/dbus/system_bus_socket'
done

helm upgrade --install kata-deploy oci://ghcr.io/kata-containers/kata-deploy-charts/kata-deploy \
  --version "${KATA_VERSION}" --namespace kube-system --wait --timeout 20m
# kata-deploy (since 4.3: a dispatcher Job and one install Job per node) labels a node once its shims
# are in place. It skips the control plane, whose taint its Jobs do not tolerate: wait on workers.
kubectl wait --for=jsonpath='{.metadata.labels.katacontainers\.io/kata-runtime}'=true node \
  -l '!node-role.kubernetes.io/control-plane' --timeout=1800s
kubectl get runtimeclass -o name | grep kata
