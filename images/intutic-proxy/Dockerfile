# intutic-proxy: Intutic's own governance proxy (github.com/intutic/intutic packages/proxy, MIT),
# the GuardrailPolicy provider "intutic-proxy" (docs/guides/intutic.md). The binary is the
# release asset Intutic publishes for the version, checked against the SHA-256 its release's
# checksums.json gives; versions are pinned in hack/versions.env by the caller (bootstrap,
# make images):
#   docker build --build-arg INTUTIC_VERSION=... --build-arg INTUTIC_PROXY_SHA256_ARM64=... \
#     --build-arg INTUTIC_PROXY_SHA256_AMD64=... images/intutic-proxy
FROM debian:bookworm-slim AS fetch
ARG INTUTIC_VERSION
ARG INTUTIC_PROXY_SHA256_ARM64
ARG INTUTIC_PROXY_SHA256_AMD64
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl && rm -rf /var/lib/apt/lists/*
RUN set -eu; \
    case "$(dpkg --print-architecture)" in \
      arm64) asset=intutic-proxy-linux-arm64; sum="${INTUTIC_PROXY_SHA256_ARM64}" ;; \
      amd64) asset=intutic-proxy-linux-x64; sum="${INTUTIC_PROXY_SHA256_AMD64}" ;; \
      *) echo "unsupported architecture" >&2; exit 1 ;; \
    esac; \
    curl -fsSL -o /intutic-proxy "https://github.com/intutic/intutic/releases/download/v${INTUTIC_VERSION}/${asset}"; \
    echo "${sum}  /intutic-proxy" | sha256sum -c -; \
    chmod 0755 /intutic-proxy

FROM debian:bookworm-slim
# ca-certificates for an upstream reached over TLS; the binary links only glibc and libgcc.
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/*
COPY --from=fetch /intutic-proxy /usr/local/bin/intutic-proxy
COPY run.sh /usr/local/bin/intutic-proxy-run
# The proxy keeps its CA, tool pins and local trace logs under ~/.intutic; SOPs are read from
# INTUTIC_SOPS_DIR (the platform mounts the policy's SOPs ConfigMap there). Empty by default,
# which enforces no SOP.
RUN useradd --uid 65532 --home-dir /home/intutic --create-home intutic && mkdir -p /etc/intutic-sops
USER 65532:65532
# Standalone: no control plane, rules from the SOP files alone. PORT is the platform's
# (intuticshim.IntuticProxyPort): the guardian keeps 4000 in the same pod.
ENV HOME=/home/intutic INTUTIC_STANDALONE=1 PORT=4100 INTUTIC_PROXY_BIND=0.0.0.0 \
    INTUTIC_SOPS_DIR=/etc/intutic-sops CONFIG_PATH=/etc/intutic/proxy-config.yaml \
    RUST_LOG=intutic_proxy=info
EXPOSE 4100
ENTRYPOINT ["/usr/local/bin/intutic-proxy-run"]
