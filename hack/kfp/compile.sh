#!/usr/bin/env bash
# Compiles hack/kfp/finetune_pipeline.py into finetune_stub.yaml and finetune_unsloth.yaml with the
# Kubeflow Pipelines SDK at KFP_VERSION, in a container. UNSLOTH_IMAGE names the Unsloth image you
# built from images/unsloth-finetune (it is not published); the checked-in YAML names
# unsloth-finetune:dev.
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
source "${ROOT_DIR}/hack/versions.env"
docker run --rm -v "${ROOT_DIR}/hack/kfp:/kfp" -e UNSLOTH_IMAGE="${UNSLOTH_IMAGE:-unsloth-finetune:dev}" \
  --user "$(id -u):$(id -g)" -e HOME=/tmp python:3.12-slim sh -c \
  "pip install --quiet --disable-pip-version-check --target /tmp/py kfp==${KFP_VERSION} kfp-kubernetes==${KFP_VERSION} \
   && PYTHONPATH=/tmp/py python /kfp/finetune_pipeline.py"
