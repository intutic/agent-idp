"""Tests for onboard.py's OCI handler, with the registry faked (no network)."""
import hashlib
import json
import os
import sys
import unittest
from unittest import mock

sys.path.insert(0, os.path.dirname(__file__))
# The image's dependencies, not needed by the code under test: stubbed, so the test runs anywhere.
for dep in ("boto3", "requests"):
    sys.modules.setdefault(dep, mock.MagicMock())
sys.modules.setdefault("botocore", mock.MagicMock())
sys.modules.setdefault("botocore.config", mock.MagicMock())
import onboard  # noqa: E402


class Resp:
    def __init__(self, status, body=b"", headers=None):
        self.status_code, self.content, self.headers = status, body, headers or {}

    def json(self):
        return json.loads(self.content)


class ParseImageRef(unittest.TestCase):
    def test_refs(self):
        cases = {
            "nvcr.io/nim/meta/llama-3.2-1b-instruct:1.12.0": ("nvcr.io", "nim/meta/llama-3.2-1b-instruct", "1.12.0"),
            "ghcr.io/x/y@sha256:abc": ("ghcr.io", "x/y", "sha256:abc"),
            "busybox": ("registry-1.docker.io", "library/busybox", "latest"),
            "rclone/rclone:1.75": ("registry-1.docker.io", "rclone/rclone", "1.75"),
            "localhost:5001/m:dev": ("localhost:5001", "m", "dev"),
        }
        for ref, want in cases.items():
            self.assertEqual(onboard.parse_image_ref(ref), want, ref)


class OnboardOCI(unittest.TestCase):
    def test_token_challenge_index_and_license(self):
        index = json.dumps({"manifests": [
            {"digest": "sha256:attest", "platform": {"os": "unknown", "architecture": "unknown"}},
            {"digest": "sha256:child", "platform": {"os": "linux", "architecture": "amd64"}}]}).encode()
        child = json.dumps({"config": {"digest": "sha256:cfg"}}).encode()
        cfg = json.dumps({"config": {"Labels": {"org.opencontainers.image.licenses": "NVIDIA-AI-Enterprise"}}}).encode()
        challenge = 'Bearer realm="https://nvcr.io/proxy_auth",scope="repository:nim/x:pull"'
        calls = []

        def get(url, headers=None, params=None, auth=None, timeout=None):
            calls.append((url, auth))
            if url == "https://nvcr.io/proxy_auth":
                self.assertEqual(params, {"scope": "repository:nim/x:pull"})
                return Resp(200, b'{"token": "t"}')
            if headers.get("Authorization") != "Bearer t":
                return Resp(401, headers={"WWW-Authenticate": challenge})
            if url.endswith("/manifests/1.0"):
                return Resp(200, index)
            if url.endswith("/manifests/sha256:child"):
                return Resp(200, child)
            if url.endswith("/blobs/sha256:cfg"):
                return Resp(200, cfg)
            return Resp(404)

        args = mock.Mock(source_ref="nvcr.io/nim/x:1.0")
        with mock.patch.dict(os.environ, {"OCI_USERNAME": "$oauthtoken", "OCI_PASSWORD": "k"}), \
                mock.patch.object(onboard.requests, "get", side_effect=get):
            digest, license_id, uri = onboard.onboard_oci(args, None)
        self.assertEqual(digest, hashlib.sha256(index).hexdigest())
        self.assertEqual(license_id, "nvidia-ai-enterprise")
        self.assertEqual(uri, f"oci://nvcr.io/nim/x@sha256:{digest}")
        self.assertIn(("https://nvcr.io/proxy_auth", ("$oauthtoken", "k")), calls)

    def test_credentials_only_for_their_registry_over_https(self):
        env = {"OCI_USERNAME": "u", "OCI_PASSWORD": "p"}
        with mock.patch.dict(os.environ, env, clear=True):
            self.assertEqual(onboard.credentials_for("nvcr.io", "https://nvcr.io/proxy_auth"), ("u", "p"))
            self.assertIsNone(onboard.credentials_for("evil.example", "https://evil.example/t"))
            self.assertIsNone(onboard.credentials_for("nvcr.io", "https://evil.example/t"), "realm on another host")
            self.assertIsNone(onboard.credentials_for("nvcr.io", "http://nvcr.io/proxy_auth"), "plain http")
            self.assertIsNone(onboard.credentials_for("nvcr.io", "https://nvcr.io.evil.example/t"))
        with mock.patch.dict(os.environ, dict(env, OCI_REGISTRY="ghcr.io"), clear=True):
            self.assertEqual(onboard.credentials_for("ghcr.io", "https://ghcr.io/token"), ("u", "p"))
            self.assertIsNone(onboard.credentials_for("nvcr.io", "https://nvcr.io/proxy_auth"))

    def test_uri_names_the_image_as_the_source_ref_does(self):
        manifest = json.dumps({"config": {}}).encode()
        for ref, name in {"ubuntu:24.04": "ubuntu", "docker.io/x/y:1": "docker.io/x/y", "localhost:5001/m:dev": "localhost:5001/m"}.items():
            with mock.patch.object(onboard.requests, "get", return_value=Resp(200, manifest)):
                _, _, uri = onboard.onboard_oci(mock.Mock(source_ref=ref), None)
            self.assertEqual(uri, f"oci://{name}@sha256:{hashlib.sha256(manifest).hexdigest()}", ref)

    def test_unentitled_credentials_say_so(self):
        with mock.patch.dict(os.environ, {"OCI_USERNAME": "u", "OCI_PASSWORD": "p"}, clear=True), \
                mock.patch.object(onboard.requests, "get", return_value=Resp(401)), \
                mock.patch.object(onboard, "fail", side_effect=SystemExit) as fail:
            with self.assertRaises(SystemExit):
                onboard.onboard_oci(mock.Mock(source_ref="nvcr.io/nim/x:1"), None)
        self.assertIn("not entitled", fail.call_args[0][0])

    def test_missing_image_fails(self):
        with mock.patch.object(onboard.requests, "get", return_value=Resp(404)), self.assertRaises(SystemExit):
            onboard.onboard_oci(mock.Mock(source_ref="ghcr.io/x/missing:1"), None)


if __name__ == "__main__":
    unittest.main()
