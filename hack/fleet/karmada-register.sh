#!/usr/bin/env bash
# Registers one kind spoke with the Karmada lane's control plane in Pull mode, as
# bootstrap-fleet-karmada.sh does, and nothing else: the spoke's operator and its FleetCluster are
# left as they are. M23d uses it to register a member again after deleting its Karmada Cluster,
# which gives it a new uid its record does not know yet.
#
#   hack/fleet/karmada-register.sh NAME REGION
#
# Needs the Karmada lane up (the port-forward to karmada-apiserver included). Same environment as
# bootstrap-fleet-karmada.sh: FLEET_KUBECONFIG, KARMADA_DATA, KARMADA_LOCAL_PORT.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=../versions.env
source "${ROOT_DIR}/hack/versions.env"
[[ $# -eq 2 ]] || { echo "usage: $0 NAME REGION" >&2; exit 2; }

FLEET_KUBECONFIG="${FLEET_KUBECONFIG:-${TMPDIR:-/tmp}/agentidp-fleet.kubeconfig}"
KARMADA_DATA="${KARMADA_DATA:-${TMPDIR:-/tmp}/agentidp-karmada}"
KARMADA_KUBECONFIG="${KARMADA_DATA}/karmada-apiserver.host.config"
KARMADA_WORK="${KARMADA_DATA}-work"

log() { printf '\n==> %s\n' "$*"; }
kctl() { kubectl --kubeconfig "${KARMADA_KUBECONFIG}" "$@"; }
# shellcheck source=lib-karmada.sh
source "${ROOT_DIR}/hack/fleet/lib-karmada.sh"

kctl get --raw /readyz >/dev/null || { echo "karmada-apiserver is not reachable through ${KARMADA_KUBECONFIG}; is the Karmada lane up?" >&2; exit 1; }
register_member "$1" "$2"
kctl get cluster "$1" -o jsonpath='{.metadata.uid}{"\n"}'
