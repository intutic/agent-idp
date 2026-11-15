"""Resolving an image tag to its digest, for sandbox services that run only images pinned by
digest (Agent Substrate classes). Speaks the OCI distribution API with anonymous bearer tokens, as
Docker Hub, GHCR and most public registries serve them; a private registry needs its digests named
in the task."""

import re

import httpx

_ACCEPT = ", ".join([
    "application/vnd.oci.image.index.v1+json",
    "application/vnd.docker.distribution.manifest.list.v2+json",
    "application/vnd.oci.image.manifest.v1+json",
    "application/vnd.docker.distribution.manifest.v2+json",
])


def split(image: str) -> tuple[str, str, str]:
    """(registry, repository, tag) of an image reference, Docker's defaults applied."""
    name, tag = image, "latest"
    last = name.rsplit("/", 1)[-1]
    if ":" in last:
        name, tag = name.rsplit(":", 1)
    first, _, rest = name.partition("/")
    if rest and ("." in first or ":" in first or first == "localhost"):
        registry, repo = first, rest
    else:
        registry, repo = "docker.io", name
    if registry == "docker.io" and "/" not in repo:
        repo = "library/" + repo
    return registry, repo, tag


async def pin(image: str, client: httpx.AsyncClient | None = None) -> str:
    """image as <registry>/<repository>@<digest>; an image already pinned is returned as it is."""
    if "@sha256:" in image:
        return image
    registry, repo, tag = split(image)
    host = "registry-1.docker.io" if registry == "docker.io" else registry
    url = f"https://{host}/v2/{repo}/manifests/{tag}"
    own = client is None
    client = client or httpx.AsyncClient(timeout=30, follow_redirects=True)
    try:
        resp = await client.head(url, headers={"Accept": _ACCEPT})
        if resp.status_code == 401:
            challenge = resp.headers.get("www-authenticate", "")
            params = dict(re.findall(r'(\w+)="([^"]*)"', challenge))
            if not challenge.lower().startswith("bearer") or "realm" not in params:
                raise ValueError(f"{image}: the registry asks for credentials ({challenge or 'no challenge'})")
            query = {k: v for k, v in params.items() if k in ("service", "scope")}
            query.setdefault("scope", f"repository:{repo}:pull")
            tok = await client.get(params["realm"], params=query)
            tok.raise_for_status()
            token = tok.json().get("token") or tok.json().get("access_token")
            resp = await client.head(url, headers={"Accept": _ACCEPT, "Authorization": f"Bearer {token}"})
        resp.raise_for_status()
        digest = resp.headers.get("docker-content-digest")
        if not digest:
            raise ValueError(f"{image}: the registry answered no Docker-Content-Digest")
        return f"{registry}/{repo}@{digest}"
    finally:
        if own:
            await client.aclose()
