#!/usr/bin/env bash
# OpenShift Local (crc, OKD preset: no pull secret) on a GCE VM with nested virtualization: the
# lane for what the MicroShift lane cannot check (Open Data Hub, OVN-Kubernetes, a full OKD).
# Recipe of lane C in docs/lanes/live-gke-lanes.md (2026-11-12). It creates billable resources:
# run it only on the user's word, and tear down with `hack/lanes/okd-crc.sh down`.
#
# Usage:
#   CONFIRM=yes hack/lanes/okd-crc.sh up     # VM + crc + OKD 4.22, ~US$0.40/h (n2-standard-8, pd-standard)
#   hack/lanes/okd-crc.sh tunnel             # forwards the cluster API to localhost:6443 over IAP
#   hack/lanes/okd-crc.sh down               # deletes the VM and its disk
# Not run end to end since it was written (2026-11-15): lane C was done by hand.
set -euo pipefail
VM="${OKD_VM:-agentidp-okd-crc}"
ZONE="${OKD_ZONE:-us-central1-a}"
MACHINE="${OKD_MACHINE:-n2-standard-8}"
CRC_VERSION="${CRC_VERSION:-2.64.0}"   # OKD 4.22, the version lanes C and D checked
REGION="${ZONE%-*}"
ROUTER="${OKD_ROUTER:-agentidp-lane-router}"
NAT="${OKD_NAT:-agentidp-lane-nat}"
gc() { gcloud compute "$@" --zone "${ZONE}"; }
ssh_vm() { gcloud compute ssh "${VM}" --zone "${ZONE}" --tunnel-through-iap -- "$@"; }

case "${1:-}" in
up)
  [ "${CONFIRM:-}" = "yes" ] || { echo "creates a billable GCE VM in $(gcloud config get-value project 2>/dev/null): rerun with CONFIRM=yes" >&2; exit 1; }
  # The VM has no external IP: a Cloud NAT gives it egress (shared with hack/lanes/gce-kvm.sh).
  gcloud compute routers describe "${ROUTER}" --region "${REGION}" >/dev/null 2>&1 ||
    gcloud compute routers create "${ROUTER}" --region "${REGION}" --network default
  gcloud compute routers nats describe "${NAT}" --router "${ROUTER}" --region "${REGION}" >/dev/null 2>&1 ||
    gcloud compute routers nats create "${NAT}" --router "${ROUTER}" --region "${REGION}" \
      --auto-allocate-nat-external-ips --nat-all-subnet-ip-ranges
  if ! gc instances describe "${VM}" >/dev/null 2>&1; then
    # pd-standard: the project's SSD quota is spent (docs/lanes/live-gke-lanes.md). No external IP:
    # reached over IAP, as the lanes were.
    gc instances create "${VM}" --machine-type "${MACHINE}" --enable-nested-virtualization \
      --image-family centos-stream-9 --image-project centos-cloud \
      --boot-disk-size 150GB --boot-disk-type pd-standard --no-address \
      --labels purpose=agentidp-lane
  fi
  ssh_vm "sudo dnf install -y -q libvirt NetworkManager tar xz >/dev/null && sudo loginctl enable-linger \$USER"
  ssh_vm "set -e; test -x ~/bin/crc || { mkdir -p ~/bin; curl -fsSL https://mirror.openshift.com/pub/openshift-v4/clients/crc/${CRC_VERSION}/crc-linux-amd64.tar.xz | tar -xJ --strip-components=1 -C ~/bin; }
    ~/bin/crc config set preset okd; ~/bin/crc config set memory 24576; ~/bin/crc config set cpus 6; ~/bin/crc config set disk-size 100
    ~/bin/crc setup && sg libvirt -c '~/bin/crc start'"
  echo "OKD up on ${VM}. Next: hack/lanes/okd-crc.sh tunnel, then follow docs/guides/openshift.md."
  ;;
tunnel)
  # api.crc.testing resolves only inside the VM; the forward makes it localhost:6443 here.
  ssh_vm "cat ~/.crc/machines/crc/kubeconfig" > /tmp/agentidp-okd-kubeconfig.yaml
  chmod 600 /tmp/agentidp-okd-kubeconfig.yaml
  cluster=$(KUBECONFIG=/tmp/agentidp-okd-kubeconfig.yaml kubectl config view -o jsonpath='{.clusters[0].name}')
  KUBECONFIG=/tmp/agentidp-okd-kubeconfig.yaml kubectl config set-cluster "${cluster}" \
    --server https://127.0.0.1:6443 --tls-server-name api.crc.testing >/dev/null
  echo "KUBECONFIG=/tmp/agentidp-okd-kubeconfig.yaml; forwarding until interrupted"
  gcloud compute ssh "${VM}" --zone "${ZONE}" --tunnel-through-iap -- -N -L 6443:api.crc.testing:6443
  ;;
down)
  gc instances delete "${VM}" --quiet || true
  if [ -z "$(gcloud compute instances list --filter labels.purpose=agentidp-lane --format 'value(name)')" ]; then
    gcloud compute routers nats delete "${NAT}" --router "${ROUTER}" --region "${REGION}" --quiet || true
    gcloud compute routers delete "${ROUTER}" --region "${REGION}" --quiet || true
  fi
  ;;
*)
  echo "usage: $0 up|tunnel|down" >&2; exit 1 ;;
esac
