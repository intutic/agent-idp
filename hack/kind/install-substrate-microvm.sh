#!/usr/bin/env bash
# Agent Substrate's microvm sandbox class on an install made by `kagent install` (which ships only
# the gVisor SandboxConfig): stage Kata's guest kernel and rootfs, virtiofsd and Cloud Hypervisor
# into Substrate's in-cluster object store (rustfs), then apply the `microvm` SandboxConfig that
# points at them. Substrate's own `ate-setup deploy sandboxconfig` does this on its kind path
# through Docker; this does it with a Job, so it works on any cluster (kind, GKE). The assets are
# downloaded inside the cluster and checked against the SHA-256 digests in Substrate's template at
# SUBSTRATE_VERSION. Nodes need /dev/kvm (GKE: a node pool with nested virtualization).
#
# Usage: KUBECONFIG=<cluster> hack/kind/install-substrate-microvm.sh
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
source "${ROOT_DIR}/hack/versions.env"
NS="${SUBSTRATE_NAMESPACE:-ate-system}"
BUCKET="${MICROVM_ASSET_BUCKET:-ate-snapshots}"
ARCH="${MICROVM_ARCH:-amd64}"
# Substrate's ate-setup pins these beside its template (cmd/ate-setup/internal/steps/microvm.go):
# its Kata, not the platform's kata-deploy (KATA_VERSION), or the template's digests do not match.
KATA_VERSION="${SUBSTRATE_KATA_VERSION}"
CLOUD_HYPERVISOR_VERSION="${CLOUD_HYPERVISOR_VERSION:-v53.0}"
TEMPLATE_URL="https://raw.githubusercontent.com/agent-substrate/substrate/v${SUBSTRATE_VERSION}/manifests/ate-install/sandboxconfig-microvm.yaml.tmpl"

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT
curl -fsSL --retry 6 --retry-all-errors -o "${WORK}/template.yaml" "${TEMPLATE_URL}"
# The template's digests for ARCH, by asset key.
digests="$(python3 - "${WORK}/template.yaml" "${ARCH}" <<'PYEOF'
import re, sys
text, arch = open(sys.argv[1]).read(), sys.argv[2]
block = text.split(f"      {arch}:\n", 1)[1]
for key, sha in re.findall(r"^        ([a-z-]+):\n(?:.*\n)*?\s+sha256: \"([0-9a-f]{64})\"", block, re.M):
    print(f"{key}={sha}")
PYEOF
)"
for key in cloud-hypervisor virtiofsd kata-kernel kata-image; do
  grep -q "^${key}=" <<<"${digests}" || { echo "no ${key} digest for ${ARCH} in ${TEMPLATE_URL}" >&2; exit 1; }
done
digest() { sed -n "s/^$1=//p" <<<"${digests}"; }
ch_asset=cloud-hypervisor-static
[[ "${ARCH}" == "arm64" ]] && ch_asset=cloud-hypervisor-static-aarch64

kubectl -n "${NS}" delete job microvm-assets --ignore-not-found --wait >/dev/null
# Substrate's NetworkPolicy admits only its own components to rustfs; this admits the Job too,
# for as long as it runs.
trap 'rm -rf "${WORK}"; kubectl -n "${NS}" delete networkpolicy microvm-assets-to-rustfs --ignore-not-found >/dev/null' EXIT
kubectl -n "${NS}" apply -f - <<YAML
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: microvm-assets-to-rustfs, namespace: ${NS}}
spec:
  podSelector: {matchLabels: {app: rustfs}}
  policyTypes: [Ingress]
  ingress:
  - from: [{podSelector: {matchLabels: {batch.kubernetes.io/job-name: microvm-assets}}}]
    ports: [{port: api, protocol: TCP}]
YAML
kubectl -n "${NS}" apply -f - <<YAML
apiVersion: batch/v1
kind: Job
metadata: {name: microvm-assets, namespace: ${NS}}
spec:
  backoffLimit: 2
  ttlSecondsAfterFinished: 600
  template:
    spec:
      restartPolicy: Never
      containers:
      - name: stage
        image: amazon/aws-cli:2.38.5
        env:
        - {name: AWS_ACCESS_KEY_ID, value: rustfsadmin}
        - {name: AWS_SECRET_ACCESS_KEY, value: rustfsadmin}
        - {name: AWS_DEFAULT_REGION, value: us-east-1}
        command: [bash, -ec]
        args:
        - |
          yum install -y -q zstd tar >/dev/null
          cd /tmp
          curl -fsSL --retry 6 --retry-all-errors -o kata.tar.zst \\
            https://github.com/kata-containers/kata-containers/releases/download/${KATA_VERSION}/kata-static-${KATA_VERSION}-${ARCH}.tar.zst
          mkdir kata && zstd -dc kata.tar.zst | tar -x -C kata
          curl -fsSL --retry 6 --retry-all-errors -o cloud-hypervisor \\
            https://github.com/cloud-hypervisor/cloud-hypervisor/releases/download/${CLOUD_HYPERVISOR_VERSION}/${ch_asset}
          cp -L kata/opt/kata/share/kata-containers/vmlinux.container kata-kernel
          cp -L kata/opt/kata/share/kata-containers/kata-containers.img kata-image
          cp -L kata/opt/kata/libexec/virtiofsd virtiofsd
          for pair in cloud-hypervisor=$(digest cloud-hypervisor) virtiofsd=$(digest virtiofsd) kata-kernel=$(digest kata-kernel) kata-image=$(digest kata-image); do
            f=\${pair%%=*} want=\${pair#*=}
            got=\$(sha256sum "\$f" | cut -d' ' -f1)
            [ "\$got" = "\$want" ] || { echo "\$f: sha256 \$got, want \$want" >&2; exit 1; }
            aws --endpoint-url http://rustfs.${NS}.svc:9000 s3 cp "\$f" "s3://${BUCKET}/microvm-assets/${ARCH}/\$want" --only-show-errors
            echo "staged \$f as microvm-assets/${ARCH}/\$want"
          done
YAML
kubectl -n "${NS}" wait job/microvm-assets --for=condition=Complete --timeout=900s
kubectl -n "${NS}" logs job/microvm-assets | grep staged
# shellcheck disable=SC2016 # the template's own placeholders, replaced literally
sed -e 's/\${BUCKET_SCHEME}/s3/g' -e "s/\${ASSET_BUCKET_NAME}/${BUCKET}/g" "${WORK}/template.yaml" | kubectl apply -f -
