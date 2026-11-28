#!/usr/bin/env python3
"""model-onboard: the aidp-model-onboarding pipeline step (ClusterWorkflowTemplate in
charts/agent-idp/templates/argo-integration/workflow-templates.yaml).

One ModelArtifact in, three facts out — written as files under --out-dir, which Argo lifts
into the Workflow's output parameters that ModelArtifactReconciler reads:

  sha256   the artifact's content hash: a manifest of every onboarded file's sha256 (sorted
           by path), hashed — so any changed or added file changes it. For an Ollama library
           model it is the registry manifest's digest, which is that model's content address.
  license  the declared license as an SPDX-style id ("apache-2.0", "mit", ...), "other" for
           a custom license, "unknown" when nothing is declared. Never invented: the model
           card's `license` field for Hugging Face, the manifest's license layer for Ollama,
           a LICENSE file for an S3 prefix, the image's licenses label for an OCI image.
  uri      where the serving engines load it from: s3://<bucket>/<prefix> for files this step
           uploaded to the platform's model store, the source's own s3:// URI for an artifact
           that already lives there (a fine-tune export), ollama://<name:tag> for a library
           model the engine pulls itself, oci://<image>@sha256:<digest> for an image that serves the
           model itself (an NVIDIA NIM), pinned to the manifest it verified.

Source types: huggingface (snapshot download of the format's files, upload to the store),
s3 (verify and hash what is already in the store), ollama (registry manifest + license blob,
no copy), oci (an image's registry manifest, no copy; OCI_USERNAME/OCI_PASSWORD for a private
registry such as NGC's nvcr.io). Anything else exits non-zero with a plain message; the artifact then reports
Verified=False/OnboardingFailed rather than a fabricated result.
"""

import argparse
import hashlib
import json
import os
import pathlib
import re
import sys
import urllib.parse

import boto3
import requests
from botocore.config import Config

OLLAMA_REGISTRY = os.environ.get("OLLAMA_REGISTRY", "https://registry.ollama.ai")

# The files each format needs to be served. Weights in other serialisations (a repo often
# carries .bin/.h5/.msgpack next to .safetensors) are left behind on purpose.
FORMAT_PATTERNS = {
    "safetensors": ["*.safetensors", "*.json", "*.txt", "*.model", "*.tiktoken", "*.jinja", "tokenizer*", "LICENSE*", "README.md"],
    "gguf": ["*.gguf", "*.json", "LICENSE*", "README.md"],
    "lora": ["adapter_*", "*.json", "LICENSE*", "README.md"],
}

# License text markers, checked in order; the first hit names the license. Only for texts
# (an Ollama license layer, an S3 LICENSE file) — Hugging Face declares an id outright.
LICENSE_MARKERS = [
    (re.compile(r"Apache License\s+Version 2\.0", re.I), "apache-2.0"),
    (re.compile(r"\bMIT License\b", re.I), "mit"),
    (re.compile(r"BSD 3-Clause", re.I), "bsd-3-clause"),
    (re.compile(r"GNU GENERAL PUBLIC LICENSE\s+Version 3", re.I), "gpl-3.0"),
    (re.compile(r"Creative Commons Attribution-NonCommercial", re.I), "cc-by-nc-4.0"),
    (re.compile(r"LLAMA 3\.\d COMMUNITY LICENSE", re.I), "llama3"),
    (re.compile(r"Gemma Terms of Use", re.I), "gemma"),
    (re.compile(r"Qwen (RESEARCH )?LICENSE AGREEMENT", re.I), "other"),
    (re.compile(r"\bLicense Agreement\b", re.I), "other"),
]


def fail(msg):
    print(f"model-onboard: {msg}", file=sys.stderr, flush=True)
    sys.exit(1)


def sha256_file(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def manifest_sha256(root):
    """Hash of the sorted "sha256  relpath" manifest of every regular file under root."""
    root = pathlib.Path(root)
    entries = []
    for p in sorted(x for x in root.rglob("*") if x.is_file() and ".cache" not in x.parts):
        entries.append((str(p.relative_to(root)), sha256_file(p)))
    manifest = "".join(f"{digest}  {rel}\n" for rel, digest in entries)
    return hashlib.sha256(manifest.encode()).hexdigest(), entries


def classify_license_text(text):
    for pattern, spdx in LICENSE_MARKERS:
        if pattern.search(text):
            return spdx
    return "unknown"


def s3_client():
    # Path-style addressing: MinIO has no wildcard DNS for virtual-hosted buckets.
    return boto3.client(
        "s3",
        endpoint_url=os.environ["AWS_ENDPOINT_URL"],
        aws_access_key_id=os.environ["AWS_ACCESS_KEY_ID"],
        aws_secret_access_key=os.environ["AWS_SECRET_ACCESS_KEY"],
        config=Config(s3={"addressing_style": "path"}),
    )


def parse_s3_uri(uri):
    m = re.match(r"^s3://([^/]+)/(.+?)/?$", uri)
    if not m:
        fail(f"not an s3://<bucket>/<prefix> URI: {uri}")
    return m.group(1), m.group(2)


def upload_dir(s3, root, bucket, prefix, entries):
    for rel, _ in entries:
        key = f"{prefix}/{rel}"
        s3.upload_file(str(pathlib.Path(root) / rel), bucket, key)
        print(f"uploaded s3://{bucket}/{key}", flush=True)


def onboard_huggingface(args, workdir):
    from huggingface_hub import HfApi, snapshot_download

    repo, _, tag = args.source_ref.partition(":")
    patterns = list(FORMAT_PATTERNS.get(args.format) or fail(f"unsupported format {args.format!r}"))
    if args.format == "gguf" and tag:
        # A GGUF repo carries one file per quantisation; "<repo>:<quant>" (Ollama's own
        # convention for hf.co pulls) picks that one.
        patterns = [f"*{tag}*.gguf"] + [p for p in patterns if not p.endswith(".gguf")]
    api = HfApi()
    info = api.model_info(repo)
    card = info.card_data.to_dict() if info.card_data is not None else {}
    license_id = (card.get("license") or "unknown")
    if license_id == "other":
        license_id = card.get("license_name") or "other"
    license_id = str(license_id).lower()

    local = snapshot_download(repo_id=repo, allow_patterns=patterns, local_dir=str(workdir / "model"))
    digest, entries = manifest_sha256(local)
    if not entries:
        fail(f"no files in {repo} match format {args.format!r} (patterns {patterns})")
    print(f"{len(entries)} file(s), manifest sha256 {digest}, license {license_id}", flush=True)
    s3 = s3_client()
    upload_dir(s3, local, args.bucket, args.prefix, entries)
    return digest, license_id, f"s3://{args.bucket}/{args.prefix}"


def onboard_s3(args, workdir):
    bucket, prefix = parse_s3_uri(args.source_ref)
    s3 = s3_client()
    keys = []
    for page in s3.get_paginator("list_objects_v2").paginate(Bucket=bucket, Prefix=prefix + "/"):
        keys.extend(o["Key"] for o in page.get("Contents", []))
    if not keys:
        fail(f"no objects under {args.source_ref}: nothing to verify")
    local = workdir / "model"
    for key in keys:
        dest = local / key[len(prefix) + 1:]
        dest.parent.mkdir(parents=True, exist_ok=True)
        s3.download_file(bucket, key, str(dest))
    digest, entries = manifest_sha256(local)
    license_id = "unknown"
    for rel, _ in entries:
        if rel.upper().startswith("LICENSE"):
            license_id = classify_license_text((local / rel).read_text(errors="replace"))
            break
    print(f"{len(entries)} object(s), manifest sha256 {digest}, license {license_id}", flush=True)
    return digest, license_id, f"s3://{bucket}/{prefix}"


def onboard_ollama(args, _workdir):
    name, _, tag = args.source_ref.partition(":")
    tag = tag or "latest"
    if "/" not in name:
        name = "library/" + name
    accept = {"Accept": "application/vnd.docker.distribution.manifest.v2+json"}
    resp = requests.get(f"{OLLAMA_REGISTRY}/v2/{name}/manifests/{tag}", headers=accept, timeout=60)
    if resp.status_code != 200:
        fail(f"ollama registry has no {name}:{tag} (HTTP {resp.status_code})")
    digest = hashlib.sha256(resp.content).hexdigest()
    manifest = resp.json()
    license_id = "unknown"
    for layer in manifest.get("layers", []):
        if layer.get("mediaType", "").endswith(".license"):
            blob = requests.get(f"{OLLAMA_REGISTRY}/v2/{name}/blobs/{layer['digest']}", timeout=60, allow_redirects=True)
            if blob.status_code == 200:
                license_id = classify_license_text(blob.text)
            break
    short = name[len("library/"):] if name.startswith("library/") else name
    print(f"ollama {short}:{tag}: manifest sha256 {digest}, license {license_id}", flush=True)
    return digest, license_id, f"ollama://{short}:{tag}"


def parse_image_ref(ref):
    """Splits an image reference into (registry, repository, reference), docker.io's
    conventions included: "nvcr.io/nim/meta/llama:1.12.0" -> ("nvcr.io", "nim/meta/llama", "1.12.0")."""
    name, digest = ref, ""
    if "@" in ref:
        name, digest = ref.split("@", 1)
    tag = ""
    last = name.rsplit("/", 1)[-1]
    if ":" in last:
        name, tag = name.rsplit(":", 1)
    first = name.split("/", 1)[0]
    if "/" in name and ("." in first or ":" in first or first == "localhost"):
        registry, repo = name.split("/", 1)
    else:
        registry, repo = "registry-1.docker.io", name
    if registry in ("docker.io", "index.docker.io"):
        registry = "registry-1.docker.io"
    if registry == "registry-1.docker.io" and "/" not in repo:
        repo = "library/" + repo
    return registry, repo, digest or tag or "latest"


def credentials_for(registry, realm):
    """OCI_USERNAME/OCI_PASSWORD, only for the registry they were issued for (OCI_REGISTRY, NGC's
    nvcr.io by default) and only to an https token service on that registry's host or under it: a
    challenge from any other registry, or naming another host, never sees them."""
    user, password = os.environ.get("OCI_USERNAME", ""), os.environ.get("OCI_PASSWORD", "")
    if not (user and password) or registry != (os.environ.get("OCI_REGISTRY") or "nvcr.io"):
        return None
    url = urllib.parse.urlparse(realm)
    host = url.hostname or ""
    if url.scheme != "https" or not (host == registry or host.endswith("." + registry)):
        return None
    return user, password


def registry_get(registry, repo, path, accept):
    """GETs a registry path, answering a Bearer challenge with a token: anonymous, or with
    credentials_for the registry, never logged."""
    url = f"https://{registry}/v2/{repo}/{path}"
    headers = {"Accept": accept}
    resp = requests.get(url, headers=headers, timeout=60)
    if resp.status_code == 401 and resp.headers.get("WWW-Authenticate", "").startswith("Bearer "):
        params = dict(re.findall(r'(\w+)="([^"]*)"', resp.headers["WWW-Authenticate"]))
        realm = params.pop("realm", "")
        if not realm.startswith(("https://", "http://")):
            fail(f"{registry} sent a token challenge without a usable realm")
        token = requests.get(realm, params=params, auth=credentials_for(registry, realm), timeout=60)
        if token.status_code != 200:
            fail(f"{registry} refused a token for {repo} (HTTP {token.status_code})")
        body = token.json()
        headers["Authorization"] = "Bearer " + (body.get("token") or body.get("access_token", ""))
        resp = requests.get(url, headers=headers, timeout=60)
    return resp


MANIFEST_TYPES = ", ".join([
    "application/vnd.oci.image.index.v1+json", "application/vnd.oci.image.manifest.v1+json",
    "application/vnd.docker.distribution.manifest.list.v2+json", "application/vnd.docker.distribution.manifest.v2+json",
])


def onboard_oci(args, _workdir):
    """An image that serves a model itself, such as an NVIDIA NIM: verified against its registry's
    manifest, whose digest is the content address the uri pins, and never copied. The licence is
    the image's org.opencontainers.image.licenses label (of its first platform), when it has one."""
    registry, repo, reference = parse_image_ref(args.source_ref)
    resp = registry_get(registry, repo, f"manifests/{reference}", MANIFEST_TYPES)
    if resp.status_code in (401, 403) and credentials_for(registry, f"https://{registry}/"):
        fail(f"{registry} gave the configured credentials no pull access to {repo} (HTTP {resp.status_code}): "
             "the account behind them is not entitled to it (for an NGC NIM, join NVIDIA's Developer Program or AI Enterprise)")
    if resp.status_code != 200:
        fail(f"{registry} has no {repo}:{reference} (HTTP {resp.status_code}); a private image needs OCI_USERNAME/OCI_PASSWORD")
    digest = hashlib.sha256(resp.content).hexdigest()
    manifest = resp.json()
    # An index: the licence of its first real platform (buildx lists attestations as unknown/unknown).
    platforms = [m for m in manifest.get("manifests") or [] if (m.get("platform") or {}).get("os") != "unknown"]
    if manifest.get("manifests"):
        manifest = {}
        if platforms:
            child = registry_get(registry, repo, f"manifests/{platforms[0]['digest']}", MANIFEST_TYPES)
            manifest = child.json() if child.status_code == 200 else {}
    license_id = "unknown"
    config = manifest.get("config", {}).get("digest")
    if config:
        blob = registry_get(registry, repo, f"blobs/{config}", "*/*")
        if blob.status_code == 200:
            labels = (blob.json().get("config") or {}).get("Labels") or {}
            declared = labels.get("org.opencontainers.image.licenses", "").strip()
            if declared:
                license_id = declared.lower()
    # The uri names the image as the source ref does, so the pool's pull matches it (pkg/nim.ImageOf).
    name = args.source_ref.split("@", 1)[0]
    if ":" in name.rsplit("/", 1)[-1]:
        name = name.rsplit(":", 1)[0]
    print(f"oci {name}:{reference}: manifest sha256 {digest}, license {license_id}", flush=True)
    return digest, license_id, f"oci://{name}@sha256:{digest}"


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--source-type", required=True)
    p.add_argument("--source-ref", required=True)
    p.add_argument("--format", required=True)
    p.add_argument("--quantization", default="none")
    p.add_argument("--bucket", required=True, help="the platform's model-store bucket")
    p.add_argument("--prefix", required=True, help="store prefix for this artifact, <namespace>/<name>")
    p.add_argument("--out-dir", default="/tmp/out")
    p.add_argument("--work-dir", default="/tmp/work")
    args = p.parse_args()

    workdir = pathlib.Path(args.work_dir)
    workdir.mkdir(parents=True, exist_ok=True)
    handlers = {"huggingface": onboard_huggingface, "s3": onboard_s3, "ollama": onboard_ollama, "oci": onboard_oci}
    handler = handlers.get(args.source_type)
    if handler is None:
        fail(f"source type {args.source_type!r} is not onboarded by this pipeline (supported: {sorted(handlers)})")
    digest, license_id, uri = handler(args, workdir)

    out = pathlib.Path(args.out_dir)
    out.mkdir(parents=True, exist_ok=True)
    for key, value in (("sha256", digest), ("license", license_id), ("uri", uri)):
        (out / key).write_text(value)
    print(json.dumps({"sha256": digest, "license": license_id, "uri": uri}), flush=True)


if __name__ == "__main__":
    main()
