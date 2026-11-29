#!/usr/bin/env bash
# OpenShift Local (crc, OKD preset: no pull secret) on a GCE VM with nested virtualization: the
# lane for what the MicroShift lane cannot check (Open Data Hub, OVN-Kubernetes, a full OKD).
# Recipe of lane C in docs/lanes/live-gke-lanes.md (2026-11-12). It creates billable resources:
# run it only on the user's word, and tear down with `hack/lanes/okd-crc.sh down`.
#
# Usage:
#   CONFIRM=yes hack/lanes/okd-crc.sh up     # VM + crc + OKD 4.22, ~US$0.40/h (n2-standard-8, pd-standard)
#   hack/lanes/okd-crc.sh images             # builds the platform images on the VM, into the node
#   hack/lanes/okd-crc.sh tunnel             # forwards the cluster API to localhost:6443 over IAP
#   hack/lanes/okd-crc.sh platform           # cert-manager, agent-sandbox, the chart (through the tunnel)
#   hack/lanes/okd-crc.sh down               # deletes the VM and its disk
# Run end to end on 2026-11-15: M59 4/4 (docs/lanes/openshift-lanes.md).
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
  for _ in $(seq 1 30); do ssh_vm true 2>/dev/null && break; sleep 10; done  # a new VM takes a while to accept SSH
  ssh_vm "sudo dnf install -y -q libvirt NetworkManager tar xz >/dev/null && sudo loginctl enable-linger \$USER"
  ssh_vm "set -e; test -x ~/bin/crc || { mkdir -p ~/bin; curl -fsSL https://mirror.openshift.com/pub/openshift-v4/clients/crc/${CRC_VERSION}/crc-linux-amd64.tar.xz | tar -xJ --strip-components=1 -C ~/bin; }
    ~/bin/crc config set preset okd; ~/bin/crc config set memory 24576; ~/bin/crc config set cpus 6; ~/bin/crc config set disk-size 100
    ~/bin/crc setup && sg libvirt -c '~/bin/crc start'"
  echo "OKD up on ${VM}. Next: hack/lanes/okd-crc.sh tunnel, then follow docs/guides/openshift.md."
  ;;
images)
  # The platform images M59 needs, built for the VM's amd64 from this checkout's HEAD and loaded
  # into the cluster node's CRI-O storage (no registry; the chart pulls IfNotPresent). The build
  # runs detached on the VM and is polled: a long silent SSH session through IAP is dropped.
  dir="idp-$(git rev-parse --short HEAD)"
  ssh_vm "sudo dnf install -y -q podman git >/dev/null; mkdir -p ~/${dir}"
  git archive HEAD | ssh_vm "tar -x -C ~/${dir}"
  # The checkout is a git archive with nothing to ignore, and podman reads the repository's
  # re-include .dockerignore differently from Docker (it left cmd/ out of the context).
  ssh_vm "cd ~/${dir} && rm -f .dockerignore && nohup sh -c '
    set -e; ip=\$(~/bin/crc ip); key=~/.crc/machines/crc/id_ed25519  # user networking: the node on 127.0.0.1:2222
    for spec in controller:Dockerfile sandbox-server:Dockerfile.sandbox-server sandbox-exec:Dockerfile.sandbox-exec; do
      img=\${spec%%:*}; df=\${spec#*:}
      podman build -q -f \$df -t ghcr.io/intutic/\$img:dev .
      podman save ghcr.io/intutic/\$img:dev | ssh -p 2222 -o StrictHostKeyChecking=no -i \$key core@\$ip sudo podman load
      echo loaded \$img
    done
    echo IMAGES-DONE' > ~/images.log 2>&1 &"
  for _ in $(seq 1 120); do
    sleep 30
    log=$(ssh_vm "tail -3 ~/images.log" 2>/dev/null || true)
    case "${log}" in *IMAGES-DONE*) echo "${log}"; break ;; *Error*|*error*|*denied*|*refused*) echo "${log}" >&2; exit 1 ;; esac
  done
  ;;
platform)
  # The chart and what M59 needs, through the tunnel (run `tunnel` first, in another terminal).
  # Every kubectl and helm below reads only this kubeconfig, and only once it names the tunnel:
  # the ambient context may be a real cluster. okd-sno.sh runs this step too, with its own
  # kubeconfig (OKD_KUBECONFIG) and more chart settings (the arguments after `platform`).
  export KUBECONFIG="${OKD_KUBECONFIG:-/tmp/agentidp-okd-kubeconfig.yaml}"
  server=$(kubectl config view --minify -o jsonpath='{.clusters[0].cluster.server}')
  [ "${server}" = "https://127.0.0.1:6443" ] || { echo "KUBECONFIG ${KUBECONFIG} names ${server:-nothing}, not the tunnel: run tunnel first" >&2; exit 1; }
  kubectl api-resources --api-group=security.openshift.io -o name | grep -q securitycontextconstraints ||
    { echo "the cluster behind the tunnel serves no SecurityContextConstraints: not OpenShift" >&2; exit 1; }
  # shellcheck source=/dev/null
  . hack/versions.env
  kubectl apply -f "https://github.com/cert-manager/cert-manager/releases/download/${CERT_MANAGER_VERSION}/cert-manager.yaml" >/dev/null
  kubectl -n cert-manager wait --for=condition=Available --timeout=600s deployment --all
  kubectl apply -f "https://github.com/kubernetes-sigs/agent-sandbox/releases/download/${AGENT_SANDBOX_VERSION}/sandbox-with-extensions.yaml" >/dev/null
  kubectl -n agent-sandbox-system wait --for=condition=Available --timeout=600s deployment --all
  kubectl apply --server-side --force-conflicts -f charts/agent-idp/crds/ >/dev/null
  cidrs=$(kubectl -n default get endpointslice -l kubernetes.io/service-name=kubernetes \
    -o jsonpath='{range .items[*].endpoints[*]}{.addresses[0]}{"/32,"}{end}')
  helm upgrade --install agentidp charts/agent-idp -n agentidp-system --create-namespace \
    -f hack/lanes/okd-values.yaml --set-string "networkPolicy.apiServerEgress.cidrs={${cidrs%,}}" \
    "${@:2}" --wait --timeout 15m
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
  echo "usage: $0 up|images|tunnel|platform|down" >&2; exit 1 ;;
esac
