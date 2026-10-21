#!/usr/bin/env bash
# Re-vendors the Open Cluster Management CRDs envtest installs (test/crds/external/ocm-*.yaml)
# from open-cluster-management.io/api at OCM_VERSION (hack/versions.env), the api release OCM
# itself pins in its go.mod. Only the kinds this operator reads or writes are vendored: the
# ManagedAgent placer's Placement, PlacementDecision, ManagedClusterSetBinding and ManifestWork;
# the webhook's ClusterClaim; and the ManagedCluster the FleetCluster reconciler observes.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck disable=SC1091
source "${ROOT_DIR}/hack/versions.env"
OUT="${ROOT_DIR}/test/crds/external"
BASE="https://raw.githubusercontent.com/open-cluster-management-io/api/${OCM_VERSION}"
while read -r name path; do
  {
    printf '# Vendored from open-cluster-management.io/api %s\n' "${path}"
    printf '# Pin: %s (OCM_VERSION, hack/versions.env)\n' "${OCM_VERSION}"
    curl -fsSL "${BASE}/${path}"
  } >"${OUT}/ocm-${name}.yaml"
  echo "wrote ${OUT}/ocm-${name}.yaml"
done <<'LIST'
managedclusters cluster/v1/0000_00_clusters.open-cluster-management.io_managedclusters.crd.yaml
clusterclaims cluster/v1alpha1/0000_02_clusters.open-cluster-management.io_clusterclaims.crd.yaml
placements cluster/v1beta1/0000_02_clusters.open-cluster-management.io_placements.crd.yaml
placementdecisions cluster/v1beta1/0000_03_clusters.open-cluster-management.io_placementdecisions.crd.yaml
managedclustersetbindings cluster/v1beta2/0000_01_clusters.open-cluster-management.io_managedclustersetbindings.crd.yaml
manifestworks work/v1/0000_00_work.open-cluster-management.io_manifestworks.crd.yaml
LIST
