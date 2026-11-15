#!/usr/bin/env bash
# Stops and deletes the MicroShift lane's Lima VM (hack/lanes/microshift-up.sh).
set -euo pipefail
VM="${MICROSHIFT_VM:-agentidp-microshift}"
limactl stop "${VM}" 2>/dev/null || true
limactl delete "${VM}" 2>/dev/null || true
rm -f "${MICROSHIFT_KUBECONFIG:-/tmp/agentidp-microshift-kubeconfig.yaml}"
