#!/usr/bin/env bash
# Stops and deletes the KVM lane's Lima VM (hack/lanes/kvm-up.sh).
set -euo pipefail
VM="${KVM_VM:-agentidp-kvm}"
limactl stop "${VM}" 2>/dev/null || true
limactl delete "${VM}" 2>/dev/null || true
rm -f "${KVM_KUBECONFIG:-/tmp/agentidp-kvm-kubeconfig.yaml}"
