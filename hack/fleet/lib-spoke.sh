# Shared by the fleet bootstraps (bootstrap-fleet.sh for OCM, bootstrap-fleet-karmada.sh): stands
# up one spoke kind cluster with the operator in its spoke profile, on the spokes named in
# SUBSTRATE_SPOKES also Agent Substrate and kagent 1.0, and on those in METERED_SPOKES (default the
# US spoke) the metering pipeline. The caller sets ROOT_DIR, CHART_DIR, FLEET_KUBECONFIG,
# AGENTIDP_NAMESPACE, SUBSTRATE_SPOKES and log(), and sources versions.env.
# shellcheck shell=bash

is_substrate_spoke() { [[ " ${SUBSTRATE_SPOKES} " == *" $1 "* ]]; }
METERED_SPOKES="${METERED_SPOKES-agentidp-spoke-us}"
is_metered_spoke() { [[ " ${METERED_SPOKES} " == *" $1 "* ]]; }

# prepare_spoke NAME creates (or reuses) kind cluster NAME and installs the operator there.
prepare_spoke() {
  local name="$1" ctx spoke_config substrate_values adk_image
  ctx="kind-${name}"
  spokectl() { kubectl --kubeconfig "${FLEET_KUBECONFIG}" --context "${ctx}" "$@"; }

  spoke_config=()
  if is_substrate_spoke "${name}"; then
    spoke_config=(--config "${ROOT_DIR}/hack/fleet/kind-spoke-substrate.yaml")
  fi
  if ! kind get clusters | grep -x "${name}" >/dev/null; then
    kind create cluster --name "${name}" --image "${KIND_NODE_IMAGE}" --kubeconfig "${FLEET_KUBECONFIG}" ${spoke_config[@]+"${spoke_config[@]}"}
  fi
  kind export kubeconfig --name "${name}" --kubeconfig "${FLEET_KUBECONFIG}"

  substrate_values=()
  if is_substrate_spoke "${name}"; then
    # A spoke created before it was named in SUBSTRATE_SPOKES lacks the feature gates, which
    # cannot be turned on in place: every Substrate pod would crash-loop on its credential bundle.
    if ! spokectl get --raw /apis/certificates.k8s.io/v1beta1 2>/dev/null | grep podcertificaterequests >/dev/null; then
      echo "${name} does not serve PodCertificateRequests; recreate it: kind delete cluster --name ${name}" >&2
      exit 1
    fi
    log "${name}: Agent Substrate ${SUBSTRATE_VERSION} + kagent ${KAGENT_V1_VERSION}"
    adk_image="$(KUBECONFIG="${FLEET_KUBECONFIG}" KUBE_CONTEXT="${ctx}" "${ROOT_DIR}/hack/kind/install-kagent-v1.sh" \
      | tee /dev/stderr | sed -n 's/^KAGENT_ADK_IMAGE=//p' | tail -1)"
    [[ -n "${adk_image}" ]] || { echo "${name}: install-kagent-v1.sh printed no KAGENT_ADK_IMAGE" >&2; exit 1; }
    substrate_values=(-f "${ROOT_DIR}/hack/fleet/spoke-values-substrate.yaml" --set-string "kagent.adkImage=${adk_image}")
  fi

  if is_metered_spoke "${name}"; then
    substrate_values+=(-f "${ROOT_DIR}/hack/fleet/spoke-values-metered.yaml")
    kind load docker-image ghcr.io/intutic/usage-ingest:dev --name "${name}"
  fi

  log "${name}: operator (spoke profile)"
  kind load docker-image ghcr.io/intutic/controller:dev --name "${name}"
  spokectl apply --server-side --force-conflicts -f "${CHART_DIR}/crds/" >/dev/null
  helm upgrade --install agentidp "${CHART_DIR}" \
    --kubeconfig "${FLEET_KUBECONFIG}" --kube-context "${ctx}" \
    -n "${AGENTIDP_NAMESPACE}" --create-namespace \
    -f "${ROOT_DIR}/hack/fleet/spoke-values.yaml" ${substrate_values[@]+"${substrate_values[@]}"} --wait --timeout 5m
  # Floating :dev tag: force the rollout so a rerun runs what was just loaded.
  spokectl -n "${AGENTIDP_NAMESPACE}" rollout restart deployment/agentidp-controller-manager
  spokectl -n "${AGENTIDP_NAMESPACE}" rollout status deployment/agentidp-controller-manager --timeout=180s

}
