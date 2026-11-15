"""Reference Kubeflow pipelines for ModelBuilds on a kubeflow-pipelines PipelineClass
(docs/guides/pipeline-classes.md). hack/kfp/compile.sh compiles them into the YAML beside this file.

The contract a pipeline meets to run a ModelBuild:
- its inputs are the build's parameters with underscores for hyphens (method, base_artifact_ref,
  base_model, dataset_type, dataset_ref, export_prefix, export_count, adapter_name, s3_prefix),
  plus the class's own parameters (PipelineClass spec.kubeflowPipelines.parameters, e.g. bucket and
  object_store_endpoint). The operator sends only the inputs a pipeline declares, converted to the
  type it declares;
- export i is written under s3://<bucket>/<export_prefix>/export-<i>/, where the build's exported
  ModelArtifacts are onboarded and verified from;
- the model store's credentials come from its Secret in the namespace Kubeflow runs pods in
  (hack/kind/install-kfp.sh copies it there).
"""

import os

from kfp import compiler, dsl, kubernetes

STORE_SECRET = "agentidp-object-store"
RCLONE_IMAGE = "docker.io/rclone/rclone:1.75.2"
UNSLOTH_IMAGE = os.environ.get("UNSLOTH_IMAGE", "unsloth-finetune:dev")

STUB_SCRIPT = r"""
set -e
method="$1"; base="$2"; dataset_type="$3"; dataset_ref="$4"; prefix="$5"; count="$6"; bucket="$7"
export HOME=/tmp RCLONE_CONFIG_STORE_TYPE=s3 RCLONE_CONFIG_STORE_PROVIDER="$9" \
  RCLONE_CONFIG_STORE_REGION="${10}" RCLONE_CONFIG_STORE_NO_CHECK_BUCKET=true
if [ -n "$8" ]; then
  export RCLONE_CONFIG_STORE_ENDPOINT="$8" RCLONE_CONFIG_STORE_FORCE_PATH_STYLE=true
fi
i=0
while [ "$i" -lt "$count" ]; do
  printf '{"stub": true, "engine": "kubeflow-pipelines", "method": "%s", "base": "%s", "dataset": "%s:%s", "export": %s}\n' \
    "$method" "$base" "$dataset_type" "$dataset_ref" "$i" \
    | rclone rcat "store:${bucket}/${prefix}/export-${i}/adapter_config.json"
  echo "published stub export $i to s3://${bucket}/${prefix}/export-${i}/"
  i=$((i + 1))
done
"""


@dsl.container_component
def publish_stub_exports(method: str, base_artifact_ref: str, dataset_type: str, dataset_ref: str,
                         export_prefix: str, export_count: int, bucket: str,
                         object_store_endpoint: str, object_store_provider: str,
                         object_store_region: str):
    return dsl.ContainerSpec(
        image=RCLONE_IMAGE,
        command=["/bin/sh", "-c", STUB_SCRIPT, "stub"],
        args=[method, base_artifact_ref, dataset_type, dataset_ref, export_prefix, export_count,
              bucket, object_store_endpoint, object_store_provider, object_store_region])


@dsl.pipeline(name="agentidp-finetune-stub",
              description="Publishes one small adapter descriptor per export, without training: "
                          "the structural lane M62 runs.")
def finetune_stub(method: str = "", base_artifact_ref: str = "", dataset_type: str = "",
                  dataset_ref: str = "", export_prefix: str = "", export_count: int = 1,
                  bucket: str = "models", object_store_endpoint: str = "",
                  object_store_provider: str = "Other", object_store_region: str = "us-east-1"):
    task = publish_stub_exports(method=method, base_artifact_ref=base_artifact_ref,
                                dataset_type=dataset_type, dataset_ref=dataset_ref,
                                export_prefix=export_prefix, export_count=export_count, bucket=bucket,
                                object_store_endpoint=object_store_endpoint,
                                object_store_provider=object_store_provider,
                                object_store_region=object_store_region)
    task.set_caching_options(False)
    kubernetes.use_secret_as_env(task, secret_name=STORE_SECRET, secret_key_to_env={
        "accessKeyId": "RCLONE_CONFIG_STORE_ACCESS_KEY_ID",
        "secretAccessKey": "RCLONE_CONFIG_STORE_SECRET_ACCESS_KEY"})


UNSLOTH_SCRIPT = r"""
set -e
if [ -n "$6" ]; then export AWS_ENDPOINT_URL="$6"; fi
export AWS_DEFAULT_REGION="$7" AWS_REQUEST_CHECKSUM_CALCULATION=when_required \
  AWS_RESPONSE_CHECKSUM_VALIDATION=when_required
exec python train.py --base-model="$1" --adapter-name="$2" --s3-prefix="$3" --max-steps="$4" \
  --s3-bucket="$5"
"""


@dsl.container_component
def unsloth_finetune(base_model: str, adapter_name: str, s3_prefix: str, max_steps: int,
                     bucket: str, object_store_endpoint: str, object_store_region: str):
    return dsl.ContainerSpec(
        image=UNSLOTH_IMAGE,
        command=["/bin/sh", "-c", UNSLOTH_SCRIPT, "unsloth"],
        args=[base_model, adapter_name, s3_prefix, max_steps, bucket, object_store_endpoint,
              object_store_region])


@dsl.pipeline(name="agentidp-finetune-unsloth",
              description="Unsloth QLoRA fine-tune of a Hugging Face base on one GPU (the Kubeflow "
                          "twin of the chart's aidp-finetune-unsloth-real); its adapter is export 0.")
def finetune_unsloth(base_model: str = "", adapter_name: str = "export-0", s3_prefix: str = "",
                     max_steps: int = 30, bucket: str = "models", object_store_endpoint: str = "",
                     object_store_region: str = "us-east-1"):
    task = unsloth_finetune(base_model=base_model, adapter_name=adapter_name, s3_prefix=s3_prefix,
                            max_steps=max_steps, bucket=bucket,
                            object_store_endpoint=object_store_endpoint,
                            object_store_region=object_store_region)
    task.set_caching_options(False)
    task.set_accelerator_type("nvidia.com/gpu").set_accelerator_limit(1)
    kubernetes.use_secret_as_env(task, secret_name=STORE_SECRET, secret_key_to_env={
        "accessKeyId": "AWS_ACCESS_KEY_ID", "secretAccessKey": "AWS_SECRET_ACCESS_KEY"})


if __name__ == "__main__":
    out = os.path.dirname(os.path.abspath(__file__))
    compiler.Compiler().compile(finetune_stub, os.path.join(out, "finetune_stub.yaml"))
    compiler.Compiler().compile(finetune_unsloth, os.path.join(out, "finetune_unsloth.yaml"))
