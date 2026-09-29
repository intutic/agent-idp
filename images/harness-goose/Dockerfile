# harness-goose: the Goose catalog harness. Build context is images/:
#   docker build -f images/harness-goose/Dockerfile --build-arg GOOSE_VERSION=v1.52.0 images
# Goose is a Rust CLI shipped as a release tarball per architecture; Python is only for arc-shim.
ARG BRIDGE_IMAGE=ghcr.io/intutic/arc-kagent-bridge:dev
FROM ${BRIDGE_IMAGE} AS bridge
FROM debian:bookworm-slim
ARG GOOSE_VERSION
ARG TARGETARCH
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl bzip2 python3 git libxcb1 libdbus-1-3 \
 && rm -rf /var/lib/apt/lists/* \
 && case "${TARGETARCH}" in amd64) arch=x86_64 ;; arm64) arch=aarch64 ;; *) echo "unsupported arch ${TARGETARCH}" >&2; exit 1 ;; esac \
 && curl -fsSL "https://github.com/aaif-goose/goose/releases/download/${GOOSE_VERSION}/goose-${arch}-unknown-linux-gnu.tar.gz" \
      | tar -xz -C /usr/local/bin ./goose && chmod 0755 /usr/local/bin/goose
WORKDIR /app
COPY arc-shim/arc_shim.py /app/arc_shim.py
COPY harness-goose/main.py /app/main.py
RUN useradd --uid 65532 --create-home harness && mkdir -p /workspace && chown 65532:65532 /workspace
USER 65532:65532
VOLUME ["/workspace"]
EXPOSE 8080
ENV PYTHONUNBUFFERED=1 PYTHONPATH=/app HOME=/home/harness GOOSE_DISABLE_KEYRING=1 GOOSE_TELEMETRY_ENABLED=false
# kagent 1.0 byo: the Harness runs `arc-kagent-bridge -- <this image's command>`.
COPY --from=bridge /arc-kagent-bridge /usr/local/bin/arc-kagent-bridge
ENTRYPOINT ["python3", "/app/main.py"]
