# Shared by the Karmada fleet scripts (bootstrap-fleet-karmada.sh, karmada-register.sh): the
# karmadactl they run on the kind network, and the registration of one member in Pull mode. The
# caller sets ROOT_DIR, KARMADA_DATA, KARMADA_WORK, FLEET_KUBECONFIG and log(), defines kctl()
# (kubectl against karmada-apiserver), and sources versions.env.
# shellcheck shell=bash

ARCH="$(uname -m)"; [ "${ARCH}" = "x86_64" ] && ARCH=amd64; [ "${ARCH}" = "aarch64" ] && ARCH=arm64
KARMADACTL="${ROOT_DIR}/bin/karmadactl-linux-${ARCH}-${KARMADA_VERSION}"
if [[ ! -x "${KARMADACTL}" ]]; then
  log "karmadactl ${KARMADA_VERSION} (linux/${ARCH}, run on the kind network)"
  base="https://github.com/karmada-io/karmada/releases/download/${KARMADA_VERSION}/karmadactl-linux-${ARCH}.tgz"
  work="$(mktemp -d)"
  curl -fsSL -o "${work}/k.tgz" "${base}"
  want="$(curl -fsSL "${base}.sha256" | awk '{print $1}')"
  got="$(shasum -a 256 "${work}/k.tgz" | awk '{print $1}')"
  [[ -n "${want}" && "${got}" == "${want}" ]] || { echo "karmadactl: sha256 ${got}, want ${want}" >&2; exit 1; }
  tar -xzf "${work}/k.tgz" -C "${work}"
  mkdir -p "${ROOT_DIR}/bin"
  install -m 0755 "${work}/karmadactl" "${KARMADACTL}"
  rm -rf "${work}"
fi
# karmadactl_ runs karmadactl in a container on the kind network, with KARMADA_DATA's parent
# (and so KARMADA_WORK) mounted.
karmadactl_() {
  local parent
  parent="$(dirname "${KARMADA_DATA}")"
  # The parent is mounted, not KARMADA_DATA itself: init removes and recreates that directory.
  # As the caller's user: on a Linux host a root container leaves KARMADA_DATA root-owned, and the
  # bootstrap's own writes into it fail (Docker Desktop maps ownership, so the Mac never showed it).
  docker run --rm --network kind --user "$(id -u):$(id -g)" -e HOME="${parent}" \
    -v "${parent}:${parent}" -v "${KARMADACTL}:/usr/local/bin/karmadactl:ro" \
    "${KARMADACTL_IMAGE:-alpine:3.20}" karmadactl "$@"
}

# register_member NAME REGION registers kind cluster NAME with Karmada in Pull mode, with the
# agent's --report-secrets=None, unless it already is. It never touches FleetClusters: a member
# registered again gets a new Cluster uid, which its record must be told (IdentityChanged).
register_member() {
  local name="$1" region="$2" register token ca_hash endpoint member
  spokectl() { kubectl --kubeconfig "${FLEET_KUBECONFIG}" --context "kind-${name}" "$@"; }
  # Register by the spoke, not Karmada's records: a recreated spoke (fleet-down) has no agent, and
  # a Cluster Karmada kept under its name is a stale identity, removed first.
  if ! spokectl -n karmada-system get deployment karmada-agent >/dev/null 2>&1 && kctl get cluster "${name}" >/dev/null 2>&1; then
    log "${name}: removing the stale Karmada Cluster of a recreated spoke"
    # Its Works keep the agent's finalizer, and that agent is gone: clear them, or the Cluster
    # waits on them for good (as for a deleted member whose agent lost its Role, M23d).
    kctl delete cluster "${name}" --wait=false >/dev/null
    for _ in $(seq 1 36); do
      kctl get cluster "${name}" >/dev/null 2>&1 || break
      for w in $(kctl -n "karmada-es-${name}" get work -o name 2>/dev/null); do
        kctl -n "karmada-es-${name}" patch "${w}" --type merge -p '{"metadata":{"finalizers":null}}' >/dev/null 2>&1 || true
      done
      sleep 5
    done
    if kctl get cluster "${name}" >/dev/null 2>&1; then echo "${name}: its stale Karmada Cluster is still there after 3 minutes" >&2; return 1; fi
  fi
  if ! kctl get cluster "${name}" >/dev/null 2>&1; then
    log "${name}: karmadactl register (Pull)"
    register="$(karmadactl_ token create --print-register-command --kubeconfig "${KARMADA_DATA}/karmada-apiserver.config")"
    token="$(sed -n 's/.*--token \([^ ]*\).*/\1/p' <<<"${register}")"
    ca_hash="$(sed -n 's/.*--discovery-token-ca-cert-hash \([^ ]*\).*/\1/p' <<<"${register}")"
    endpoint="$(awk '{for (i=1;i<=NF;i++) if ($i=="register") {print $(i+1); exit}}' <<<"${register}")"
    [[ -n "${token}" && -n "${ca_hash}" && -n "${endpoint}" ]] || { echo "could not read the register command: ${register}" >&2; return 1; }
    # Registering again (the Cluster was deleted): register refuses the previous agent's objects.
    # (--ignore-not-found does not cover a missing namespace: a new spoke has none yet.)
    if spokectl get ns karmada-system >/dev/null 2>&1; then
      spokectl -n karmada-system delete deployment/karmada-agent serviceaccount/karmada-agent-sa secret/karmada-kubeconfig \
        --ignore-not-found --wait=true >/dev/null
    fi
    member="${KARMADA_WORK}/${name}-internal.config"
    kind get kubeconfig --internal --name "${name}" >"${member}"
    karmadactl_ register "${endpoint}" --token "${token}" --discovery-token-ca-cert-hash "${ca_hash}" \
      --cluster-name "${name}" --cluster-region "${region}" --kubeconfig "${member}"
    rm -f "${member}"
  fi
  # No member credentials on the control plane: the agent reports none (register does not set it).
  # karmadactl register puts every flag in the container's command.
  if ! spokectl -n karmada-system get deployment karmada-agent -o jsonpath='{.spec.template.spec.containers[0].command}' | grep -q -- '--report-secrets=None'; then
    spokectl -n karmada-system patch deployment karmada-agent --type json \
      -p '[{"op":"add","path":"/spec/template/spec/containers/0/command/-","value":"--report-secrets=None"}]'
  fi
  spokectl -n karmada-system rollout status deployment/karmada-agent --timeout=180s
  for _ in $(seq 1 60); do
    [[ "$(kctl get cluster "${name}" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null)" == "True" ]] && break
    sleep 5
  done
  [[ "$(kctl get cluster "${name}" -o jsonpath='{.spec.syncMode}')" == "Pull" ]] || { echo "${name} registered, but not in Pull mode" >&2; return 1; }
}
