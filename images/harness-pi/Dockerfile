# harness-pi: Pi (@earendil-works/pi-coding-agent, MIT), a coding agent, in RPC mode on arc-shim's
# Pi family adapter (images/arc-shim/arc_pi.py). On the ACP family's base image for its Node and
# arc-shim; its own adapter replaces the ACP one. Build context is images/:
#   docker build -f images/harness-pi/Dockerfile --build-arg PI_VERSION=1.4.0 images
ARG ACP_BASE_IMAGE=ghcr.io/intutic/harness-acp-base:dev
FROM ${ACP_BASE_IMAGE}
ARG PI_VERSION
USER root
RUN --mount=type=bind,from=node:24-bookworm-slim,source=/usr/local/lib/node_modules/npm,target=/usr/local/lib/node_modules/npm \
    npm install -g "@earendil-works/pi-coding-agent@${PI_VERSION}" && npm cache clean --force
COPY arc-shim/arc_pi.py /app/
COPY harness-pi/main.py /app/main.py
USER 65532:65532
