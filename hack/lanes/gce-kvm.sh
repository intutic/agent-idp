#!/usr/bin/env bash
# The large KVM lane: a GCE VM with nested virtualization running the dev kind lane
# (hack/kind/bootstrap.sh, the whole platform) with /dev/kvm in its nodes, plus Substrate's microvm
# class, for the specs the Lima lane cannot hold (M53's microvm spec needs the whole platform, more
# than the Lima VM's 12 GiB). It creates billable resources (the VM, and a Cloud NAT for its egress,
# since it has no external IP): tear down with `hack/lanes/gce-kvm.sh down`.
#
# Usage:
#   CONFIRM=yes hack/lanes/gce-kvm.sh up      # VM + kind + platform + microvm class (~1.5 h)
#     KVM_GCE_BOOTSTRAP_ENV='WITH_PUTER=1'     # settings for hack/kind/bootstrap.sh on the VM
#     KVM_GCE_CREATE_FLAGS='--provisioning-model=SPOT --instance-termination-action=DELETE --max-run-duration=10h'
#                                              # extra flags for the VM's create (Spot, a self-delete backstop)
#   hack/lanes/gce-kvm.sh e2e '<focus>'       # runs e2e specs in the VM, e.g. 'M53:|M54:'
#   hack/lanes/gce-kvm.sh kubevirt             # KubeVirt + the KubeVirt sandbox provider, with KVM (M64)
#   hack/lanes/gce-kvm.sh kata                 # kata-deploy with every shim, QEMU included (M58)
#   hack/lanes/gce-kvm.sh fetch <path>         # copies a file the VM wrote back here, e.g. a conformance report
#   hack/lanes/gce-kvm.sh down                # deletes the VM, its disk and the NAT
set -euo pipefail
cd "$(dirname "$0")/../.."
VM="${KVM_GCE_VM:-agentidp-kvm-gce}"
ZONE="${KVM_GCE_ZONE:-us-central1-a}"
REGION="${ZONE%-*}"
MACHINE="${KVM_GCE_MACHINE:-n2-custom-6-49152}"   # 6 vCPU, 48 GiB: the platform requests ~5.2 CPU
ROUTER="${KVM_GCE_ROUTER:-agentidp-lane-router}"
NAT="${KVM_GCE_NAT:-agentidp-lane-nat}"
GO_VERSION="${GO_VERSION:-1.26.0}"
ssh_vm() { gcloud compute ssh "${VM}" --zone "${ZONE}" --tunnel-through-iap -- "$@"; }

case "${1:-}" in
up)
  [ "${CONFIRM:-}" = "yes" ] || { echo "creates a billable GCE VM and Cloud NAT: rerun with CONFIRM=yes" >&2; exit 1; }
  # shellcheck source=/dev/null
  . hack/versions.env
  gcloud compute routers describe "${ROUTER}" --region "${REGION}" >/dev/null 2>&1 ||
    gcloud compute routers create "${ROUTER}" --region "${REGION}" --network default
  gcloud compute routers nats describe "${NAT}" --router "${ROUTER}" --region "${REGION}" >/dev/null 2>&1 ||
    gcloud compute routers nats create "${NAT}" --router "${ROUTER}" --region "${REGION}" \
      --auto-allocate-nat-external-ips --nat-all-subnet-ip-ranges
  if ! gcloud compute instances describe "${VM}" --zone "${ZONE}" >/dev/null 2>&1; then
    # pd-standard: the project's SSD quota is small (docs/lanes/live-gke-lanes.md). Its IOPS scale
    # with size: at 200 GB the platform's install saturated it and helm --wait timed out (2026-11-17).
    gcloud compute instances create "${VM}" --zone "${ZONE}" --machine-type "${MACHINE}" \
      --enable-nested-virtualization --min-cpu-platform "Intel Cascade Lake" \
      --image-family ubuntu-2404-lts-amd64 --image-project ubuntu-os-cloud \
      --boot-disk-size "${KVM_GCE_DISK:-1000GB}" --boot-disk-type pd-standard --no-address --labels purpose=agentidp-lane \
      ${KVM_GCE_CREATE_FLAGS:-}
  fi
  for _ in $(seq 1 30); do ssh_vm true 2>/dev/null && break; sleep 10; done
  ssh_vm "set -e; test -c /dev/kvm
    sudo apt-get update -qq && sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq docker.io docker-buildx make python3 python3-venv jq git curl bzip2 xz-utils unzip >/dev/null
    sudo usermod -aG docker \$USER
    command -v kind || { sudo curl -fsSLo /usr/local/bin/kind https://kind.sigs.k8s.io/dl/${KIND_VERSION}/kind-linux-amd64 && sudo chmod +x /usr/local/bin/kind; }
    command -v kubectl || { sudo curl -fsSLo /usr/local/bin/kubectl https://dl.k8s.io/release/\$(curl -fsSL https://dl.k8s.io/release/stable.txt)/bin/linux/amd64/kubectl && sudo chmod +x /usr/local/bin/kubectl; }
    command -v helm || curl -fsSL https://raw.githubusercontent.com/helm/helm/main/scripts/get-helm-3 | bash
    test -x /usr/local/go/bin/go || curl -fsSL https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz | sudo tar -C /usr/local -xz
    # kind runs many nodes' worth of inotify watchers.
    sudo sysctl -qw fs.inotify.max_user_watches=1048576 fs.inotify.max_user_instances=8192
    # Kata's QEMU shims need vhost-vsock and vhost-net, which a kind node sees only if the host had
    # them when the node started (hack/kind/install-kata.sh).
    sudo modprobe vhost_vsock && sudo modprobe vhost_net && printf 'vhost_vsock\nvhost_net\n' | sudo tee /etc/modules-load.d/kata.conf >/dev/null"
  # The repository at HEAD (committed work only).
  ssh_vm "mkdir -p ~/idp"
  git archive HEAD | ssh_vm "tar -x -C ~/idp"
  ssh_vm "cd ~/idp && export PATH=\$PATH:/usr/local/go/bin && sg docker -c 'env ${KVM_GCE_BOOTSTRAP_ENV:-} hack/kind/bootstrap.sh' > ~/bootstrap.log 2>&1" ||
    { ssh_vm "tail -40 ~/bootstrap.log"; exit 1; }
  ssh_vm "cd ~/idp && sg docker -c 'kind get kubeconfig --name agentidp > ~/kind.yaml' && KUBECONFIG=~/kind.yaml hack/kind/install-substrate-microvm.sh"
  echo "KVM lane up on ${VM}. Next: hack/lanes/gce-kvm.sh e2e 'M53:'"
  ;;
kubevirt)
  ssh_vm "cd ~/idp && export PATH=\$PATH:/usr/local/go/bin KUBECONFIG=~/kind.yaml && sg docker -c 'hack/kind/install-kubevirt.sh'"
  ;;
kata)
  ssh_vm "cd ~/idp && KATA_FC=${KATA_FC:-0} KUBECONFIG=~/kind.yaml sg docker -c 'hack/kind/install-kata.sh'"
  ;;
fetch)
  # Into a temporary file first: a failed copy must not leave an empty file in the tree.
  tmp="$(mktemp)"
  ssh_vm "cat ~/idp/${2:?path}" > "${tmp}" && [ -s "${tmp}" ] && mv "${tmp}" "${2}" || { rm -f "${tmp}"; echo "could not fetch ${2}" >&2; exit 1; }
  ;;
e2e)
  ssh_vm "cd ~/idp && export PATH=\$PATH:/usr/local/go/bin KUBECONFIG=~/kind.yaml && sg docker -c \"E2E_SKIP_MANAGER_BUILD=true KIND_CLUSTER=agentidp go test -tags=e2e ./test/e2e/ -v -ginkgo.v -ginkgo.focus='${2:?focus}' -ginkgo.timeout=90m -timeout 95m\""
  ;;
down)
  gcloud compute instances delete "${VM}" --zone "${ZONE}" --quiet || true
  # The NAT is shared with the other lane VMs (okd-crc.sh): kept while one runs.
  if [ -n "$(gcloud compute instances list --filter labels.purpose=agentidp-lane --format 'value(name)')" ]; then
    echo "another lane VM is running: kept ${NAT}"; exit 0
  fi
  # A GKE lane in the region reuses it too (a region's network takes one NAT for every subnet, and
  # bootstrap-serving-gke.sh uses the one it finds): deleting it would cut that cluster's egress.
  if [ -n "$(gcloud container clusters list --filter "location~^${REGION}" --format 'value(name)')" ]; then
    echo "a GKE cluster in ${REGION} may use it: kept ${NAT}; rerun down after deleting the cluster"; exit 0
  fi
  gcloud compute routers nats delete "${NAT}" --router "${ROUTER}" --region "${REGION}" --quiet || true
  gcloud compute routers delete "${ROUTER}" --region "${REGION}" --quiet || true
  ;;
*)
  echo "usage: $0 up|e2e <focus>|kubevirt|kata|fetch <path>|down" >&2; exit 1 ;;
esac
