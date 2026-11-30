#!/usr/bin/env bash
# Kata Containers in a kind cluster whose host has /dev/kvm (the GCE KVM lane): kata-deploy, pinned,
# with every shim working, QEMU ones included (M58; a kind node is a container, unlike the nodes
# kata-deploy is made for). Run on the kind host, with KUBECONFIG pointing at the cluster:
#
#   KUBECONFIG=~/kind.yaml hack/kind/install-kata.sh
#
#   KIND_CLUSTER=agentidp   the cluster
#   KATA_SHM_SIZE=16g       each node's /dev/shm (see below)
#   KATA_FC=1               also Firecracker (kata-fc, amd64), on a devmapper thin-pool per node
#   KATA_FC_POOL_SIZE=60G   each pool's sparse data file on the host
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
#
# Firecracker shares no filesystem with its guest, so an image reaches it as a block device:
# containerd's devmapper snapshotter, which kata-deploy leaves to the user (try-kata-fc.values.yaml).
# Device-mapper names are global to the host's kernel, which every node shares, so each node gets a
# thin-pool of its own, built on the host from sparse loop files; the node gets its device node
# (it copied /dev at start), dmsetup, and containerd's devmapper plugin with udev off
# (DM_DISABLE_UDEV: no udev runs in a node, so dmsetup makes the thin devices' nodes itself). kind
# builds its nodes' containerd without the devmapper snapshotter, so each node's binary is swapped
# for containerd's own release of the same version (checksum-checked), which has it (found on the
# GCE KVM lane, 2026-11-30). Two more things a node lacks for it: /dev/dm-N nodes (the shim
# resolves the thin device to one, and no udev makes them: "Could not resolve symlink for source
# /dev/dm-2"), made ahead for the first 1024 minors; and the layers of images it pulled, which
# kind's containerd discards once unpacked for overlayfs (discard_unpacked_layers), so devmapper
# had nothing to unpack: kept from now on, and an image pulled before is removed so it is pulled
# again (images kind loads keep theirs). The loop devices do not survive a host reboot: rerun this script after
# one.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
source "${ROOT_DIR}/hack/versions.env"
CLUSTER="${KIND_CLUSTER:-agentidp}"
SHM_SIZE="${KATA_SHM_SIZE:-16g}"
FC="${KATA_FC:-0}"
FC_POOL_SIZE="${KATA_FC_POOL_SIZE:-60G}"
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

fc_values=()
if [ "${FC}" = 1 ]; then
  [ "$(uname -m)" = x86_64 ] || { echo "Firecracker is amd64 only" >&2; exit 1; }
  sudo modprobe dm_thin_pool
  command -v dmsetup >/dev/null || sudo apt-get install -y -qq dmsetup >/dev/null
  for node in $(kind get nodes --name "${CLUSTER}"); do
    pool="kata-fc-${node}"
    if ! sudo dmsetup status "${pool}" >/dev/null 2>&1; then
      dir="/var/lib/kata-fc/${node}"
      sudo mkdir -p "${dir}"
      sudo truncate -s "${FC_POOL_SIZE}" "${dir}/data"
      sudo truncate -s 4G "${dir}/meta"
      data="$(sudo losetup --find --show "${dir}/data")"
      meta="$(sudo losetup --find --show "${dir}/meta")"
      sudo dd if=/dev/zero of="${meta}" bs=4096 count=1 status=none   # a fresh pool's metadata starts zeroed
      sectors="$(( $(sudo blockdev --getsize64 "${data}") / 512 ))"
      # 64 KiB blocks, a 32768-block low-water mark, and no zeroing of newly provisioned blocks.
      sudo dmsetup create "${pool}" --table "0 ${sectors} thin-pool ${meta} ${data} 128 32768 1 skip_block_zeroing"
    fi
    docker exec "${node}" sh -c 'command -v dmsetup >/dev/null || { apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq dmsetup >/dev/null; }'
    if ! docker exec "${node}" ctr plugins ls | grep -q devmapper; then
      version="$(docker exec "${node}" containerd --version | awk '{print $3}')"
      version="${version#v}"
      tmp="$(mktemp -d)"
      tarball="containerd-${version}-linux-amd64.tar.gz"
      curl -fsSL -o "${tmp}/${tarball}" "https://github.com/containerd/containerd/releases/download/v${version}/${tarball}"
      curl -fsSL -o "${tmp}/${tarball}.sha256sum" "https://github.com/containerd/containerd/releases/download/v${version}/${tarball}.sha256sum"
      (cd "${tmp}" && sha256sum -c "${tarball}.sha256sum" >/dev/null && tar -xzf "${tarball}" bin/containerd)
      docker cp "${tmp}/bin/containerd" "${node}:/usr/local/bin/containerd.release"
      docker exec "${node}" sh -c 'cp /usr/local/bin/containerd /usr/local/bin/containerd.kind && mv /usr/local/bin/containerd.release /usr/local/bin/containerd'
      rm -rf "${tmp}"
    fi
    docker exec "${node}" env DM_DISABLE_UDEV=1 dmsetup mknodes "${pool}"
    docker exec "${node}" sh -c 'major="$(awk "\$2 == \"device-mapper\" {print \$1}" /proc/devices)"
      i=0; while [ "$i" -lt 1024 ]; do [ -e "/dev/dm-$i" ] || mknod -m 660 "/dev/dm-$i" b "${major}" "$i"; i=$((i + 1)); done'
    docker exec "${node}" sed -i 's/discard_unpacked_layers = true/discard_unpacked_layers = false/' /etc/containerd/config.toml
    # Images pulled while layers were discarded cannot unpack to devmapper: drop them by name (never
    # a prune, which empties the node of what kind loaded), so the next pod pulls them again. Only
    # pulled images are incomplete, so each can be pulled again. One a running container uses stays
    # (and fails under kata-fc) until that container is gone: rerun this script then.
    for ref in $(docker exec "${node}" ctr -n k8s.io images check | awk '$4 == "incomplete" {print $1}'); do
      docker exec "${node}" crictl rmi "${ref}" >/dev/null 2>&1 || true
    done
    docker exec "${node}" grep -q 'snapshotter.v1.devmapper' /etc/containerd/config.toml ||
      docker exec -i "${node}" sh -c 'cat >> /etc/containerd/config.toml' <<EOF

[plugins.'io.containerd.snapshotter.v1.devmapper']
  pool_name = "${pool}"
  root_path = "/var/lib/containerd/devmapper"
  base_image_size = "10GB"
  discard_blocks = true
EOF
    docker exec "${node}" sh -c 'mkdir -p /etc/systemd/system/containerd.service.d &&
      printf "[Service]\nEnvironment=DM_DISABLE_UDEV=1\n" > /etc/systemd/system/containerd.service.d/devmapper.conf &&
      systemctl daemon-reload && systemctl restart containerd'
    for _ in $(seq 1 30); do
      docker exec "${node}" ctr plugins ls 2>/dev/null | grep -q 'devmapper.*ok' && break
      sleep 2
    done
    docker exec "${node}" ctr plugins ls | grep devmapper | grep -q ok || { echo "${node}: containerd's devmapper plugin is not ok" >&2; exit 1; }
  done
  # The shim block kata-deploy keeps only in its Firecracker profile (try-kata-fc.values.yaml).
  fc_values=(--set shims.fc.enabled=true --set 'shims.fc.supportedArches={amd64}'
    --set shims.fc.containerd.snapshotter=devmapper)
fi

helm upgrade --install kata-deploy oci://ghcr.io/kata-containers/kata-deploy-charts/kata-deploy \
  --version "${KATA_VERSION}" --namespace kube-system --wait --timeout 20m "${fc_values[@]}"
# kata-deploy (since 4.3: a dispatcher Job and one install Job per node) labels a node once its shims
# are in place. It skips the control plane, whose taint its Jobs do not tolerate: wait on workers.
kubectl wait --for=jsonpath='{.metadata.labels.katacontainers\.io/kata-runtime}'=true node \
  -l '!node-role.kubernetes.io/control-plane' --timeout=1800s
kubectl get runtimeclass -o name | grep kata
