#!/usr/bin/env bash
# Single-node OKD on a GCE VM with nested virtualization: the OpenShift lane for what needs /dev/kvm
# (Kata) and for kagent 1.0 with Agent Substrate (docs/guides/openshift.md). Lane D's runbook in
# docs/lanes/openshift-lanes.md, scripted. It creates billable resources (the VM and its disks, a
# boot image and its bucket, a static internal address, a private DNS zone, the shared lane NAT):
# run it only on the user's word, and tear down with `hack/lanes/okd-sno.sh down`.
#
# Usage, in order:
#   CONFIRM=yes hack/lanes/okd-sno.sh up    # image (below), network, VM, the install (~1 h)
#   CONFIRM=yes hack/lanes/okd-sno.sh image # only the ignition and the boot image (no VM)
#   hack/lanes/okd-sno.sh tunnel            # the API on localhost:6443 (and the lane registry on
#                                           # localhost:5001 once it exists), until interrupted
#   hack/lanes/okd-sno.sh wait              # until every ClusterOperator is Available
#   hack/lanes/okd-sno.sh prepare           # storage, feature gates, CRI-O low ports, lane registry
#   hack/lanes/okd-sno.sh images            # our images, built on the node into CRI-O's storage
#   hack/lanes/okd-sno.sh substrate         # SCC grants, then kagent 1.0 with Substrate
#   hack/lanes/okd-sno.sh platform          # cert-manager, agent-sandbox, the chart (with Substrate
#                                           # sandbox services and metering, for M54)
#   hack/lanes/okd-sno.sh kata              # kata-deploy, and the runtime-rs handler for CRI-O
#   hack/lanes/okd-sno.sh down              # deletes everything `up` created
#   hack/lanes/okd-sno.sh ssh [cmd]         # a shell on the node, as core
#
# Everything the lane writes locally lives in OKD_SNO_STATE (default ~/.agentidp-okd-sno): the
# installer's directory with the cluster's admin kubeconfig, the node's SSH key, the live ISO.
set -euo pipefail
cd "$(dirname "$0")/../.."
# shellcheck source=/dev/null
. hack/versions.env
VM="${OKD_SNO_VM:-agentidp-okd-sno}"
ZONE="${OKD_ZONE:-us-central1-a}"
REGION="${ZONE%-*}"
MACHINE="${OKD_SNO_MACHINE:-n2-custom-8-40960}"   # lane D's size: 8 vCPU, 40 GiB
STATE="${OKD_SNO_STATE:-${HOME}/.agentidp-okd-sno}"
ROUTER="${OKD_ROUTER:-agentidp-lane-router}"
NAT="${OKD_NAT:-agentidp-lane-nat}"
CLUSTER_NAME=sno
BASE_DOMAIN=aidp.internal
ZONE_NAME=agentidp-lane-sno
KUBECONFIG_FILE=/tmp/agentidp-okd-sno-kubeconfig.yaml
PROJECT="$(gcloud config get-value project 2>/dev/null)"
BUCKET="gs://${PROJECT}-agentidp-lane-sno"
IMAGE="${VM}-live"
ADDRESS="${VM}-ip"
# Pinned by digest: the coreos-installer build lane D used, and GNU tar for GCE's image format.
COREOS_INSTALLER=quay.io/coreos/coreos-installer@sha256:6f48c735dd84156672d756a9a43434e75ceea5114f128c07d680fdc3e2d6ed79
UBUNTU=docker.io/library/ubuntu:24.04@sha256:2198e4c65076e9cb0b3d695219df667c0e3b0072da64ca3c2648aca17dcecaf5
REGISTRY_IMAGE=docker.io/library/registry:2@sha256:a3d8aaa63ed8681a604f1dea0aa03f100d5895b6a58ace528858a7b332415373
gc() { gcloud compute "$@"; }
log() { echo "==> okd-sno: $*"; }

# The node has no external address and runs no guest agent: plain SSH with the lane's key, through
# an IAP tunnel opened per connection (a long-lived background tunnel dies, lane D found).
node_ip() { gc addresses describe "${ADDRESS}" --region "${REGION}" --format 'value(address)'; }
ssh_node() {
  ssh -i "${STATE}/id_ed25519" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR \
    -o ServerAliveInterval=30 \
    -o ProxyCommand="gcloud compute start-iap-tunnel ${VM} 22 --listen-on-stdin --zone ${ZONE} --verbosity=warning" \
    "core@${VM}" "$@"
}
# Every kubectl and helm below reads only the lane's kubeconfig, and only once it names the tunnel:
# the ambient context may be a real cluster.
use_lane() {
  export KUBECONFIG="${KUBECONFIG_FILE}"
  local server
  server=$(kubectl config view --minify -o jsonpath='{.clusters[0].cluster.server}' 2>/dev/null || true)
  [ "${server}" = "https://127.0.0.1:6443" ] || { echo "${KUBECONFIG} names ${server:-nothing}, not the tunnel: run tunnel first" >&2; exit 1; }
  kubectl api-resources --api-group=security.openshift.io -o name | grep -q securitycontextconstraints ||
    { echo "the cluster behind the tunnel serves no SecurityContextConstraints: not OpenShift" >&2; exit 1; }
}

case "${1:-}" in
image)
  mkdir -p "${STATE}/bin"
  # 1. The installer, for this machine.
  installer="${STATE}/bin/openshift-install-${OKD_VERSION}"
  if [ ! -x "${installer}" ]; then
    case "$(uname -s)/$(uname -m)" in
      Darwin/arm64) asset=openshift-install-mac-arm64 ;; Darwin/x86_64) asset=openshift-install-mac ;;
      Linux/aarch64) asset=openshift-install-linux-arm64 ;; *) asset=openshift-install-linux ;;
    esac
    base="https://github.com/okd-project/okd/releases/download/${OKD_VERSION}"
    curl -fsSL -o "${STATE}/installer.tgz" "${base}/${asset}-${OKD_VERSION}.tar.gz"
    want=$(curl -fsSL "${base}/sha256sum.txt" | awk -v f="${asset}-${OKD_VERSION}.tar.gz" '$2 == f {print $1}')
    got=$(shasum -a 256 "${STATE}/installer.tgz" | awk '{print $1}')
    [ -n "${want}" ] && [ "${got}" = "${want}" ] || { echo "${asset}: sha256 ${got}, want ${want:-none}" >&2; exit 1; }
    tar -xzf "${STATE}/installer.tgz" -C "${STATE}/bin" openshift-install && mv "${STATE}/bin/openshift-install" "${installer}"
    rm -f "${STATE}/installer.tgz"
  fi
  [ -f "${STATE}/id_ed25519" ] || ssh-keygen -q -t ed25519 -N '' -C agentidp-okd-sno -f "${STATE}/id_ed25519"

  # 2. The ignition: bootstrap in place onto the VM's second disk (device name scos). OKD needs no
  # pull secret; the installer still wants one.
  if ! gc images describe "${IMAGE}" >/dev/null 2>&1; then
    rm -rf "${STATE}/install" && mkdir -p "${STATE}/install"
    cat >"${STATE}/install/install-config.yaml" <<EOF
apiVersion: v1
baseDomain: ${BASE_DOMAIN}
metadata: {name: ${CLUSTER_NAME}}
compute: [{name: worker, replicas: 0}]
controlPlane: {name: master, replicas: 1}
networking:
  networkType: OVNKubernetes
  clusterNetwork: [{cidr: 10.200.0.0/14, hostPrefix: 23}]
  serviceNetwork: [172.30.0.0/16]
  machineNetwork: [{cidr: 10.128.0.0/20}]
platform: {none: {}}
bootstrapInPlace: {installationDisk: /dev/disk/by-id/google-scos}
pullSecret: '{"auths":{"fake":{"auth":"aWQ6cGFzcwo="}}}'
sshKey: '$(cat "${STATE}/id_ed25519.pub")'
EOF
    "${installer}" create single-node-ignition-config --dir "${STATE}/install"
    # 3. The SCOS live ISO this release installs from, with the ignition embedded and the console
    # on the serial port (the swap below reads it), made a GCE image: the ISO as a raw disk.
    iso_url=$("${installer}" coreos print-stream-json | python3 -c 'import json,sys; print(json.load(sys.stdin)["architectures"]["x86_64"]["artifacts"]["metal"]["formats"]["iso"]["disk"]["location"])')
    [ -f "${STATE}/live.iso" ] && [ "$(cat "${STATE}/live.iso.url" 2>/dev/null)" = "${iso_url}" ] ||
      { curl -fsSL -o "${STATE}/live.iso" "${iso_url}" && echo "${iso_url}" >"${STATE}/live.iso.url"; }
    cp "${STATE}/live.iso" "${STATE}/sno.iso"
    docker run --rm --platform linux/amd64 -v "${STATE}:/data" -w /data "${COREOS_INSTALLER}" \
      iso ignition embed -fi install/bootstrap-in-place-for-live-iso.ign sno.iso
    docker run --rm --platform linux/amd64 -v "${STATE}:/data" -w /data "${COREOS_INSTALLER}" \
      iso kargs modify -a console=ttyS0,115200n8 sno.iso
    docker run --rm -v "${STATE}:/data" -w /data "${UBUNTU}" sh -c \
      'cp sno.iso disk.raw && truncate -s 2G disk.raw && tar --format=oldgnu -Sczf sno-image.tar.gz disk.raw && rm disk.raw'
    gcloud storage buckets describe "${BUCKET}" >/dev/null 2>&1 ||
      gcloud storage buckets create "${BUCKET}" --location "${REGION}" --uniform-bucket-level-access
    gcloud storage cp "${STATE}/sno-image.tar.gz" "${BUCKET}/sno-image.tar.gz"
    gc images create "${IMAGE}" --source-uri "${BUCKET}/sno-image.tar.gz" --labels purpose=agentidp-lane
    rm -f "${STATE}/sno.iso" "${STATE}/sno-image.tar.gz"
  fi

  ;;
up)
  [ "${CONFIRM:-}" = "yes" ] || { echo "creates a billable GCE VM, disks, an image and a DNS zone in ${PROJECT}: rerun with CONFIRM=yes" >&2; exit 1; }
  CONFIRM=yes "$0" image
  # 4. Network: the shared NAT (the node pulls from quay.io and docker.io), a fixed internal address,
  # and a private zone for the names OKD needs (api, api-int, *.apps), all on that address.
  gc routers describe "${ROUTER}" --region "${REGION}" >/dev/null 2>&1 ||
    gc routers create "${ROUTER}" --region "${REGION}" --network default
  gc routers nats describe "${NAT}" --router "${ROUTER}" --region "${REGION}" >/dev/null 2>&1 ||
    gc routers nats create "${NAT}" --router "${ROUTER}" --region "${REGION}" \
      --auto-allocate-nat-external-ips --nat-all-subnet-ip-ranges
  gc addresses describe "${ADDRESS}" --region "${REGION}" >/dev/null 2>&1 ||
    gc addresses create "${ADDRESS}" --region "${REGION}" --subnet default
  ip=$(node_ip)
  gcloud dns managed-zones describe "${ZONE_NAME}" >/dev/null 2>&1 ||
    gcloud dns managed-zones create "${ZONE_NAME}" --dns-name "${BASE_DOMAIN}." --visibility private \
      --networks default --description "agentidp single-node OKD lane"
  for name in api api-int '*.apps'; do
    fqdn="${name}.${CLUSTER_NAME}.${BASE_DOMAIN}."
    gcloud dns record-sets describe "${fqdn}" --zone "${ZONE_NAME}" --type A >/dev/null 2>&1 ||
      gcloud dns record-sets create "${fqdn}" --zone "${ZONE_NAME}" --type A --ttl 60 --rrdatas "${ip}"
  done

  # 5. The VM: the live image as its boot disk, the install's disk beside it. pd-standard: the
  # project's SSD quota is small (docs/lanes/live-gke-lanes.md).
  if ! gc instances describe "${VM}" --zone "${ZONE}" >/dev/null 2>&1; then
    gc instances create "${VM}" --zone "${ZONE}" --machine-type "${MACHINE}" \
      --enable-nested-virtualization --min-cpu-platform "Intel Cascade Lake" \
      --image "${IMAGE}" --boot-disk-size 10GB --boot-disk-type pd-standard \
      --create-disk "name=${VM}-root,device-name=scos,size=300GB,type=pd-standard,auto-delete=yes" \
      --network-interface "subnet=default,private-network-ip=${ip},no-address" \
      --metadata serial-port-enable=TRUE --labels purpose=agentidp-lane
  fi

  # 6. The live system bootstraps, writes the installed system to the second disk and reboots. GCE
  # would boot the live image again, so at that second boot (a second kernel banner on the serial
  # console; the reboot itself prints nothing) the boot disk is swapped for the installed one. The
  # second live boot needs many minutes before it would touch the disk again.
  boot_disk=$(gc instances describe "${VM}" --zone "${ZONE}" --format 'value(disks[0].source.basename())')
  if [ "${boot_disk}" != "${VM}-root" ]; then
    log "waiting for the install to write the disk and reboot (30-60 minutes)"
    for i in $(seq 1 120); do
      banners=$(gc instances get-serial-port-output "${VM}" --zone "${ZONE}" 2>/dev/null | grep -c 'Linux version' || true)
      [ "${banners}" -ge 2 ] && break
      [ "${i}" = 120 ] && { echo "no reboot after 60 minutes: read the serial console" >&2; exit 1; }
      sleep 30
    done
    log "install written: booting the installed disk"
    gc instances stop "${VM}" --zone "${ZONE}"
    gc instances detach-disk "${VM}" --zone "${ZONE}" --disk "${boot_disk}"
    gc instances detach-disk "${VM}" --zone "${ZONE}" --disk "${VM}-root"
    gc instances attach-disk "${VM}" --zone "${ZONE}" --disk "${VM}-root" --device-name scos --boot
    gc instances set-disk-auto-delete "${VM}" --zone "${ZONE}" --disk "${VM}-root"
    gc disks delete "${boot_disk}" --zone "${ZONE}" --quiet
    gc instances start "${VM}" --zone "${ZONE}"
  fi

  # 7. The kubeconfig, through the tunnel, and the cluster's own finish (another 20-40 minutes).
  cp "${STATE}/install/auth/kubeconfig" "${KUBECONFIG_FILE}" && chmod 600 "${KUBECONFIG_FILE}"
  cluster=$(KUBECONFIG="${KUBECONFIG_FILE}" kubectl config view -o jsonpath='{.clusters[0].name}')
  KUBECONFIG="${KUBECONFIG_FILE}" kubectl config set-cluster "${cluster}" --server https://127.0.0.1:6443 \
    --tls-server-name "api.${CLUSTER_NAME}.${BASE_DOMAIN}" >/dev/null
  echo "Installed system booting on ${VM}. Next: hack/lanes/okd-sno.sh tunnel (in another terminal), then prepare."
  ;;
tunnel)
  # The API on localhost:6443 and, once prepare made it, the lane registry on localhost:5001.
  forwards=(-L 6443:127.0.0.1:6443)
  # prepare records the registry's address: the API is reachable only through this tunnel.
  reg=$(cat "${STATE}/registry-ip" 2>/dev/null || true)
  [ -n "${reg}" ] && forwards+=(-L "5001:${reg}:5000")
  echo "KUBECONFIG=${KUBECONFIG_FILE}; forwarding ${forwards[*]} until interrupted"
  # Reconnects: sshd is not up for minutes after the installed system boots, and IAP drops sessions.
  # Rerun tunnel after prepare to add the registry forward.
  while true; do
    ssh_node -N -o ExitOnForwardFailure=yes "${forwards[@]}" || true
    echo "tunnel dropped: reconnecting in 15 s" >&2
    sleep 15
  done
  ;;
wait)
  # The cluster is up when every ClusterOperator is Available and none is Degraded, and the
  # ClusterVersion says the release is applied (it lags the operators by a few minutes).
  export KUBECONFIG="${KUBECONFIG_FILE}"
  for _ in $(seq 1 120); do
    cos=$(kubectl get clusteroperators -o jsonpath='{range .items[*]}{.metadata.name}={.status.conditions[?(@.type=="Available")].status}{.status.conditions[?(@.type=="Degraded")].status}{"\n"}{end}' 2>/dev/null || true)
    cv=$(kubectl get clusterversion version -o jsonpath='{.status.conditions[?(@.type=="Available")].status}' 2>/dev/null || true)
    [ -n "${cos}" ] && ! grep -qv '=TrueFalse$' <<<"${cos}" && [ "${cv}" = True ] && { log "every ClusterOperator Available, the release applied"; exit 0; }
    sleep 30
  done
  echo "ClusterOperators not settled:" >&2; grep -v '=TrueFalse$' <<<"${cos:-unreachable}" >&2; exit 1
  ;;
prepare)
  use_lane
  # A default StorageClass (kagent's PostgreSQL, Substrate's object store, MinIO): the local-path
  # provisioner, privileged, its directory labelled for containers.
  ssh_node "sudo mkdir -p /var/local-path-provisioner && sudo chcon -R -t container_file_t /var/local-path-provisioner"
  kubectl apply -f "https://raw.githubusercontent.com/rancher/local-path-provisioner/${LOCAL_PATH_PROVISIONER_VERSION}/deploy/local-path-storage.yaml" >/dev/null
  kubectl -n local-path-storage patch configmap local-path-config --type merge -p \
    '{"data":{"config.json":"{\"nodePathMap\":[{\"node\":\"DEFAULT_PATH_FOR_NON_LISTED_NODES\",\"paths\":[\"/var/local-path-provisioner\"]}]}"}}'
  oc_scc() { kubectl create clusterrolebinding "agentidp-lane-scc-$1-$(echo "$2" | tr ':/' '--')" --clusterrole "system:openshift:scc:$1" "--$3=$2" --dry-run=client -o yaml | kubectl apply -f - >/dev/null; }
  oc_scc privileged system:serviceaccounts:local-path-storage group
  kubectl -n local-path-storage rollout restart deploy/local-path-provisioner >/dev/null
  kubectl -n local-path-storage rollout status deploy/local-path-provisioner --timeout=300s
  kubectl annotate storageclass local-path storageclass.kubernetes.io/is-default-class=true --overwrite >/dev/null
  # Substrate needs PodCertificateRequest and ClusterTrustBundle (CustomNoUpgrade: this cluster can
  # never be upgraded), and CRI-O must let a non-root container bind 443. Both reboot the node.
  kubectl patch featuregate cluster --type merge -p '{"spec":{"featureSet":"CustomNoUpgrade","customNoUpgrade":{"enabled":["PodCertificateRequest","ClusterTrustBundle","ClusterTrustBundleProjection"]}}}'
  kubectl patch kubeapiserver cluster --type merge -p '{"spec":{"unsupportedConfigOverrides":{"apiServerArguments":{"runtime-config":["certificates.k8s.io/v1beta1=true"]}}}}'
  conf=$(printf '[crio.runtime]\ndefault_sysctls = ["net.ipv4.ip_unprivileged_port_start=0"]\n' | base64 | tr -d '\n')
  kubectl apply -f - <<EOF
apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  name: 99-agentidp-lane-crio-low-ports
  labels: {machineconfiguration.openshift.io/role: master}
spec:
  config:
    ignition: {version: 3.2.0}
    storage:
      files:
      - {path: /etc/crio/crio.conf.d/99-agentidp-low-ports, mode: 420, overwrite: true, contents: {source: "data:text/plain;base64,${conf}"}}
EOF
  log "waiting for the node to take the feature set and the CRI-O drop-in (it reboots; 20-40 minutes)"
  sleep 120
  for _ in $(seq 1 90); do
    kubectl get --raw /apis/certificates.k8s.io/v1beta1 >/dev/null 2>&1 &&
      kubectl wait mcp/master --for=condition=Updated --timeout=10s >/dev/null 2>&1 && break
    sleep 30
  done
  kubectl get --raw /apis/certificates.k8s.io/v1beta1 >/dev/null && kubectl wait mcp/master --for=condition=Updated --timeout=60s
  # The lane registry: atelet pulls actor images by digest, as kind's kind-registry serves them.
  kubectl create namespace agentidp-lane-registry --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  kubectl apply -f - <<EOF >/dev/null
apiVersion: apps/v1
kind: Deployment
metadata: {name: registry, namespace: agentidp-lane-registry}
spec:
  selector: {matchLabels: {app: registry}}
  template:
    metadata: {labels: {app: registry}}
    spec:
      containers:
      - name: registry
        image: ${REGISTRY_IMAGE}
        ports: [{containerPort: 5000}]
        volumeMounts: [{name: data, mountPath: /var/lib/registry}]
      volumes: [{name: data, emptyDir: {}}]
---
apiVersion: v1
kind: Service
metadata: {name: registry, namespace: agentidp-lane-registry}
spec: {selector: {app: registry}, ports: [{port: 5000, targetPort: 5000}]}
EOF
  kubectl -n agentidp-lane-registry rollout status deploy/registry --timeout=300s
  kubectl -n agentidp-lane-registry get svc registry -o jsonpath='{.spec.clusterIP}' >"${STATE}/registry-ip"
  echo "Prepared. Restart tunnel to forward the registry on localhost:5001, then: images"
  ;;
images)
  use_lane
  # Our images, built on the node from this checkout's HEAD by root's podman, whose storage CRI-O
  # shares (the chart pulls IfNotPresent). The build runs detached and is polled: a long silent SSH
  # session through IAP is dropped. podman reads the repository's re-include .dockerignore
  # differently from Docker (it left cmd/ out of the context), so the archive drops it.
  dir="idp-$(git rev-parse --short HEAD)"
  ssh_node "mkdir -p ~/${dir}"
  git archive HEAD | ssh_node "tar -x -C ~/${dir} && rm -f ~/${dir}/.dockerignore"
  ssh_node "cd ~/${dir} && nohup bash -c '
    set -e
    b() { sudo podman build -q -t ghcr.io/intutic/\$1:dev \"\${@:2}\"; echo built \$1; }
    b controller -f Dockerfile .
    b sandbox-server -f Dockerfile.sandbox-server .
    b sandbox-exec -f Dockerfile.sandbox-exec .
    b usage-ingest -f Dockerfile.usage-ingest .
    b arc-kagent-bridge -f sdk/go/arc/cmd/arc-kagent-bridge/Dockerfile .
    b harness-echo -f images/harness-echo/Dockerfile --build-arg BRIDGE_IMAGE=ghcr.io/intutic/arc-kagent-bridge:dev .
    echo IMAGES-DONE' > ~/images.log 2>&1 &"
  for _ in $(seq 1 120); do
    sleep 30
    out=$(ssh_node "tail -3 ~/images.log" 2>/dev/null || true)
    case "${out}" in *IMAGES-DONE*) echo "${out}"; break ;; *rror*|*denied*) echo "${out}" >&2; exit 1 ;; esac
  done
  # The exec daemon Substrate actors mount goes to the lane registry, by digest (M54).
  reg=$(kubectl -n agentidp-lane-registry get svc registry -o jsonpath='{.spec.clusterIP}')
  ssh_node "sudo podman push -q --tls-verify=false ghcr.io/intutic/sandbox-exec:dev ${reg}:5000/sandbox-exec:dev"
  ;;
substrate)
  use_lane
  # docs/guides/openshift.md, Agent Substrate and kagent: the SCCs first, then kagent's installer.
  for ns in kagent ate-system; do kubectl create namespace "${ns}" --dry-run=client -o yaml | kubectl apply -f - >/dev/null; done
  # --api-versions: offline, helm sees no SecurityContextConstraints and renders the SCC empty.
  # Stamped as the release's, so the chart's install in `platform` adopts them.
  helm template agentidp charts/agent-idp -n agentidp-system --api-versions security.openshift.io/v1 \
    --show-only templates/operator/substrate-scc.yaml >"${STATE}/substrate-scc.yaml"
  kubectl apply -f "${STATE}/substrate-scc.yaml" >/dev/null
  kubectl label -f "${STATE}/substrate-scc.yaml" --overwrite app.kubernetes.io/managed-by=Helm >/dev/null
  kubectl annotate -f "${STATE}/substrate-scc.yaml" --overwrite meta.helm.sh/release-name=agentidp \
    meta.helm.sh/release-namespace=agentidp-system >/dev/null
  # kagent's bundled PostgreSQL runs as root with the runtime/default seccomp profile, which anyuid
  # does not allow: anyuid plus that profile.
  kubectl get scc anyuid -o json | python3 -c '
import json, sys
s = json.load(sys.stdin)
for k in ("uid", "resourceVersion", "creationTimestamp", "generation", "managedFields"):
    s["metadata"].pop(k, None)
s["metadata"]["name"] = "agentidp-lane-anyuid-seccomp"
s["metadata"]["annotations"] = {}
s["metadata"].pop("labels", None)
s["seccompProfiles"] = ["runtime/default"]
s["users"], s["groups"], s["priority"] = [], [], None
print(json.dumps(s))' | kubectl apply -f - >/dev/null
  oc_scc() { kubectl create clusterrolebinding "agentidp-lane-scc-$1-$(echo "$2" | tr ':/' '--')" --clusterrole "system:openshift:scc:$1" "--$3=$2" --dry-run=client -o yaml | kubectl apply -f - >/dev/null; }
  # As YAML: kubectl create clusterrole refuses `use`, a verb discovery does not list for SCCs.
  for scc in agentidp-lane-anyuid-seccomp agent-substrate; do
    kubectl apply -f - >/dev/null <<EOF
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: "system:openshift:scc:${scc}"}
rules: [{apiGroups: [security.openshift.io], resources: [securitycontextconstraints], resourceNames: [${scc}], verbs: [use]}]
EOF
  done
  oc_scc agent-substrate ate-system:atelet serviceaccount
  oc_scc agent-substrate kagent:kagent-default serviceaccount
  oc_scc nonroot-v2 ate-system:rustfs serviceaccount
  oc_scc nonroot-v2 ate-system:k8s-credential-provider serviceaccount
  oc_scc agentidp-lane-anyuid-seccomp system:serviceaccounts:kagent group
  reg=$(kubectl -n agentidp-lane-registry get svc registry -o jsonpath='{.spec.clusterIP}')
  ATELET_LOCAL_REGISTRY="${reg}:5000" READY_TIMEOUT=900s hack/kind/install-kagent-v1.sh | tee "${STATE}/kagent-install.log"
  ;;
platform)
  use_lane
  adk=$(sed -n 's/^KAGENT_ADK_IMAGE=//p' "${STATE}/kagent-install.log" | tail -1)
  [ -n "${adk}" ] || { echo "no KAGENT_ADK_IMAGE in ${STATE}/kagent-install.log: run substrate first" >&2; exit 1; }
  exec_digest=$(curl -fsSI -H 'Accept: application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json' \
    http://localhost:5001/v2/sandbox-exec/manifests/dev | awk 'tolower($1)=="docker-content-digest:" {print $2}' | tr -d '\r')
  [[ "${exec_digest}" == sha256:* ]] || { echo "no sandbox-exec in the lane registry on localhost:5001: run images, and restart tunnel" >&2; exit 1; }
  OKD_KUBECONFIG="${KUBECONFIG_FILE}" hack/lanes/okd-crc.sh platform \
    --set-string "kagent.adkImage=${adk}" \
    --set-string "sandboxService.substrateExecImage=localhost:5001/sandbox-exec@${exec_digest}" \
    --set-json 'operator.env.runtimeClassNames={"kata":"kata-qemu-runtime-rs"}' \
    --set kagent.substrateSandboxes.enabled=true --set metering.enabled=true
  ;;
kata)
  use_lane
  # kata-deploy 4.3.1 in its default job mode, with its SELinux policy (its installer runs
  # unprivileged in either mode, so it needs the policy on an enforcing node) and only the Rust
  # shim, the one whose pods live under CRI-O 1.35. Its stages load the policy and put the shim in
  # /opt/kata, but the cri stage's domain cannot write OKD's /etc/crio/crio.conf.d (labelled
  # container_config_t), so that stage fails and fails the release's hook: the handler is written
  # here, and the node labelled as kata-deploy would. The release then reads failed; the shim's
  # binary is what counts.
  kubectl create namespace kata-deploy --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  oc_scc() { kubectl create clusterrolebinding "agentidp-lane-scc-$1-$(echo "$2" | tr ':/' '--')" --clusterrole "system:openshift:scc:$1" "--$3=$2" --dry-run=client -o yaml | kubectl apply -f - >/dev/null; }
  oc_scc privileged system:serviceaccounts:kata-deploy group
  helm upgrade --install kata-deploy oci://ghcr.io/kata-containers/kata-deploy-charts/kata-deploy \
    --version "${KATA_VERSION}" --namespace kata-deploy --set selinux.enabled=true \
    --set shims.disableAll=true --set shims.qemu-runtime-rs.enabled=true --wait --timeout 20m ||
    echo "kata-deploy's release failed (its cri stage, expected on OKD): checking the shim it installed" >&2
  ssh_node "test -x /opt/kata/runtime-rs/bin/containerd-shim-kata-v2" ||
    { echo "no runtime-rs shim on the node: kubectl -n kata-deploy logs -l kata-deploy-job-dispatcher/owner=kata-deploy-install --all-containers" >&2; exit 1; }
  ssh_node "sudo tee /etc/crio/crio.conf.d/99-kata-deploy >/dev/null <<'EOF'
[crio.runtime.runtimes.kata-qemu-runtime-rs]
runtime_path = \"/opt/kata/runtime-rs/bin/containerd-shim-kata-v2\"
runtime_type = \"vm\"
runtime_root = \"/run/vc\"
runtime_config_path = \"/opt/kata/share/defaults/kata-containers/runtime-rs/configuration-qemu-runtime-rs.toml\"
privileged_without_host_devices = true
EOF
sudo systemctl restart crio"
  node=$(kubectl get nodes -o jsonpath='{.items[0].metadata.name}')
  kubectl label node "${node}" katacontainers.io/kata-runtime=true kata-deploy.katacontainers.io/default=true --overwrite >/dev/null
  kubectl get runtimeclass kata-qemu-runtime-rs
  ;;
ssh)
  shift; ssh_node "$@"
  ;;
down)
  gc instances delete "${VM}" --zone "${ZONE}" --quiet 2>/dev/null || true
  for d in "${VM}" "${VM}-root"; do gc disks delete "${d}" --zone "${ZONE}" --quiet 2>/dev/null || true; done
  gc images delete "${IMAGE}" --quiet 2>/dev/null || true
  gcloud storage rm --recursive "${BUCKET}" --quiet 2>/dev/null || true
  for name in api api-int '*.apps'; do
    gcloud dns record-sets delete "${name}.${CLUSTER_NAME}.${BASE_DOMAIN}." --zone "${ZONE_NAME}" --type A --quiet 2>/dev/null || true
  done
  gcloud dns managed-zones delete "${ZONE_NAME}" --quiet 2>/dev/null || true
  gc addresses delete "${ADDRESS}" --region "${REGION}" --quiet 2>/dev/null || true
  # The NAT is shared with the other lanes (gce-kvm.sh, okd-crc.sh): kept while one of them, or a
  # GKE cluster in the region, may use it.
  if [ -z "$(gc instances list --filter labels.purpose=agentidp-lane --format 'value(name)')" ] &&
     [ -z "$(gcloud container clusters list --filter "location~^${REGION}" --format 'value(name)')" ]; then
    gc routers nats delete "${NAT}" --router "${ROUTER}" --region "${REGION}" --quiet 2>/dev/null || true
    gc routers delete "${ROUTER}" --region "${REGION}" --quiet 2>/dev/null || true
  fi
  rm -f "${KUBECONFIG_FILE}"
  echo "Deleted the lane. ${STATE} keeps the installer and the live ISO for the next run."
  ;;
*)
  echo "usage: $0 up|tunnel|wait|prepare|images|substrate|platform|kata|ssh [cmd]|down" >&2; exit 1 ;;
esac
