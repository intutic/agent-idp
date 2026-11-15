"""Filters Kubeflow Pipelines' standalone manifests for hack/kind/install-kfp.sh (see its header):
drops the argoproj.io CRDs, which would replace the platform's full CRDs with minimal ones; drops
the Deployments a v2 run through the API never uses (the UI and what serves only it, and the v1
metadata writer); labels the kubeflow namespace for Kueue. Reads <dir>/{cluster,agnostic}.yaml and
writes <dir>/kfp-cluster.yaml and <dir>/kfp.yaml."""

import sys

import yaml

KUEUE_LABELS = {"kueue-managed": "true", "kueue.openshift.io/managed": "true"}

# The UI, its visualization server (a Jupyter kernel), its TensorBoard viewer controller, its
# gRPC-web proxy to ML Metadata, and the v1 metadata writer (amd64-only at 2.18.0). The platform
# runs builds through the API: none of these takes part in a v2 run, and on kind they cost a busy
# node real CPU (the visualization kernel and the emulated writer).
UNUSED = {"ml-pipeline-ui", "ml-pipeline-visualizationserver", "ml-pipeline-viewer-crd",
          "metadata-envoy-deployment", "metadata-writer"}


def main(work: str) -> None:
    for src, dst in (("cluster", "kfp-cluster"), ("agnostic", "kfp")):
        with open(f"{work}/{src}.yaml") as f:
            docs = [d for d in yaml.safe_load_all(f) if d]
        out = []
        for doc in docs:
            kind = doc.get("kind")
            if kind == "CustomResourceDefinition" and doc["spec"]["group"] == "argoproj.io":
                continue
            if kind == "Deployment" and doc["metadata"]["name"] in UNUSED:
                continue
            if kind == "Namespace":
                doc["metadata"].setdefault("labels", {}).update(KUEUE_LABELS)
            out.append(doc)
        with open(f"{work}/{dst}.yaml", "w") as f:
            yaml.safe_dump_all(out, f, sort_keys=False)


if __name__ == "__main__":
    main(sys.argv[1])
