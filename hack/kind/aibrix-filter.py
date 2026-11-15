"""Filters AIBrix's two standalone bundles for hack/kind/install-aibrix.sh (see its header): drops
every webhook configuration, runs the adapter controller with the runtime sidecar and without
webhooks, and lowers requests. Reads <dir>/{model-adapter,autoscaler}-controller.yaml and writes
<dir>/aibrix.yaml."""

import sys

import yaml


def main(work: str) -> None:
    out = []
    for bundle in ("model-adapter-controller", "autoscaler-controller"):
        with open(f"{work}/{bundle}.yaml") as f:
            docs = list(yaml.safe_load_all(f))
        for doc in docs:
            if not doc:
                continue
            kind = doc.get("kind")
            if kind in ("MutatingWebhookConfiguration", "ValidatingWebhookConfiguration"):
                continue
            if kind == "Deployment":
                for c in doc["spec"]["template"]["spec"]["containers"]:
                    if c["name"] == "manager" and bundle == "model-adapter-controller":
                        c["args"] = c.get("args", []) + ["--enable-runtime-sidecar=true", "--disable-webhook"]
                    c["resources"] = {"requests": {"cpu": "50m", "memory": "64Mi"},
                                      "limits": {"cpu": "500m", "memory": "512Mi"}}
            out.append(doc)
    with open(f"{work}/aibrix.yaml", "w") as f:
        yaml.safe_dump_all(out, f, sort_keys=False)


if __name__ == "__main__":
    main(sys.argv[1])
