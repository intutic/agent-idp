import httpx
import pytest

from agentidp_harbor.registry import pin, split

DIGEST = "sha256:" + "ab" * 32


@pytest.mark.parametrize("image,want", [
    ("python:3.12-slim-bookworm", ("docker.io", "library/python", "3.12-slim-bookworm")),
    ("alexgshaw/adaptive", ("docker.io", "alexgshaw/adaptive", "latest")),
    ("ghcr.io/org/img:1", ("ghcr.io", "org/img", "1")),
    ("localhost:5001/tasks/x:v2", ("localhost:5001", "tasks/x", "v2")),
])
def test_split(image, want):
    assert split(image) == want


async def test_pin_follows_the_bearer_challenge():
    seen = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append((request.method, str(request.url)))
        if request.url.host == "auth.docker.io":
            assert request.url.params["scope"] == "repository:library/python:pull"
            return httpx.Response(200, json={"token": "anon"})
        if request.headers.get("authorization") != "Bearer anon":
            return httpx.Response(401, headers={"www-authenticate":
                'Bearer realm="https://auth.docker.io/token",service="registry.docker.io",scope="repository:library/python:pull"'})
        assert "manifest.list" in request.headers["accept"]
        return httpx.Response(200, headers={"docker-content-digest": DIGEST})

    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as client:
        assert await pin("python:3.12", client) == f"docker.io/library/python@{DIGEST}"
    assert seen[0] == ("HEAD", "https://registry-1.docker.io/v2/library/python/manifests/3.12")
    assert await pin(f"x@{DIGEST}") == f"x@{DIGEST}"
