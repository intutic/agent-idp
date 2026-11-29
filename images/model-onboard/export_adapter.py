"""Publishes the newest LoRA adapter an OpenRL loop saved (save_state) to a build's export.

An openrl build's last step, on Argo (aidp-rl-openrl) and on a kueue-job class's openrl pipeline:
the server's data is read-only at /data, and the adapter's files go to
s3://$S3_BUCKET/$PARAM_S3_PREFIX/$PARAM_ADAPTER_NAME/, which is export 0's location.
"""
import os
import pathlib
import sys


def newest_adapter(data):
    found = sorted(pathlib.Path(data, "checkpoints").glob("*/weights/*/*/adapter_model.safetensors"),
                   key=lambda p: p.stat().st_mtime)
    return found[-1].parent if found else None


def main():
    adapter = newest_adapter(os.environ.get("OPENRL_DATA", "/data"))
    if adapter is None:
        sys.exit("the RL loop saved no adapter (save_state): nothing to export")
    import boto3

    bucket = os.environ["S3_BUCKET"]
    prefix = f"{os.environ['PARAM_S3_PREFIX']}/{os.environ.get('PARAM_ADAPTER_NAME', 'export-0')}"
    s3 = boto3.client("s3")
    for f in sorted(adapter.iterdir()):
        if f.is_file():
            s3.upload_file(str(f), bucket, f"{prefix}/{f.name}")
            print(f"uploaded s3://{bucket}/{prefix}/{f.name}", flush=True)


if __name__ == "__main__":
    main()
