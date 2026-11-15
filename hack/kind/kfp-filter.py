"""Filters Kubeflow Pipelines' standalone manifests for hack/kind/install-kfp.sh (see its header):
drops the argoproj.io CRDs, which would replace the platform's full CRDs with minimal ones, labels
the kubeflow namespace for Kueue, and swaps each image given as <image>=<ref> (an amd64-only image
pinned to its amd64 manifest on arm64 nodes). Reads <dir>/{cluster,agnostic}.yaml and writes
<dir>/kfp-cluster.yaml and <dir>/kfp.yaml.

    kfp-filter.py <dir> [<image>=<ref> ...]"""

import sys

import yaml

KUEUE_LABELS = {"kueue-managed": "true", "kueue.openshift.io/managed": "true"}


def main(work: str, swaps: dict) -> None:
    for src, dst in (("cluster", "kfp-cluster"), ("agnostic", "kfp")):
        with open(f"{work}/{src}.yaml") as f:
            docs = [d for d in yaml.safe_load_all(f) if d]
        out = []
        for doc in docs:
            kind = doc.get("kind")
            if kind == "CustomResourceDefinition" and doc["spec"]["group"] == "argoproj.io":
                continue
            if kind == "Namespace":
                doc["metadata"].setdefault("labels", {}).update(KUEUE_LABELS)
            if kind == "Deployment":
                spec = doc["spec"]["template"]["spec"]
                for c in spec.get("containers", []) + spec.get("initContainers", []):
                    c["image"] = swaps.get(c["image"], c["image"])
            out.append(doc)
        with open(f"{work}/{dst}.yaml", "w") as f:
            yaml.safe_dump_all(out, f, sort_keys=False)


if __name__ == "__main__":
    main(sys.argv[1], dict(a.split("=", 1) for a in sys.argv[2:]))
