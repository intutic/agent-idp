# harness-cursor: Cursor's agent CLI (`agent`), an Agent Client Protocol agent (`agent acp`) on a
# model Cursor hosts, on the ACP family's base image. Build context is images/. The CLI is
# proprietary (Cursor's terms): this project never publishes the built image. Build it yourself
# and push it to your own registry (docs/guides/byo-harness.md, "Claude Code" shows how). The
# class is off until a smoke run with your own Cursor key (hack/vendor-smoke.sh cursor) shows it
# works: how the CLI sends its key is not documented, so only a real account can show it.
#
# Its agent talks to Cursor's own hosts, so an agent of this class uses model.backend Vendor: the
# egress gateway intercepts *.cursor.sh, and the CLI's key here is the placeholder the gateway
# replaces with the real one (docs/guides/vendor-models.md).
ARG ACP_BASE_IMAGE=ghcr.io/intutic/harness-acp-base:dev
FROM ${ACP_BASE_IMAGE}
ARG CURSOR_CLI_VERSION
ARG CURSOR_CLI_SHA256_ARM64
ARG CURSOR_CLI_SHA256_X64
ARG TARGETARCH
USER root
RUN set -eu; \
    case "${TARGETARCH:-$(dpkg --print-architecture)}" in \
      arm64) arch=arm64 sum="${CURSOR_CLI_SHA256_ARM64}" ;; \
      amd64) arch=x64 sum="${CURSOR_CLI_SHA256_X64}" ;; \
      *) echo "no Cursor CLI for this architecture" >&2; exit 1 ;; \
    esac; \
    apt-get update && apt-get install -y --no-install-recommends curl && rm -rf /var/lib/apt/lists/*; \
    curl -fsSL -o /tmp/cursor.tgz "https://downloads.cursor.com/lab/${CURSOR_CLI_VERSION}/linux/${arch}/agent-cli-package.tar.gz"; \
    echo "${sum}  /tmp/cursor.tgz" | sha256sum -c -; \
    mkdir -p /opt/cursor-agent; tar --strip-components=1 -xzf /tmp/cursor.tgz -C /opt/cursor-agent; rm /tmp/cursor.tgz; \
    ln -s /opt/cursor-agent/cursor-agent /usr/local/bin/agent
USER 65532:65532
# Node's fetch takes HTTPS_PROXY only with NODE_USE_ENV_PROXY (Cursor's own proxy guidance); the
# shim points NODE_EXTRA_CA_CERTS at the agent's egress CA.
# The agent's model by the CLI's global --model (Cursor's own model names); MCP servers and the
# agent's commands approved up front (--approve-mcps, --force): the platform's sandbox contains
# what it does.
ENV ACP_COMMAND="agent --model {model} --approve-mcps --force acp" ACP_AUTH_METHOD=cursor_login \
    ACP_HARNESS_NAME=harness-cursor ACP_SYSTEM_FILE=AGENTS.md \
    CURSOR_API_KEY=agentidp-vendor-key-held-by-the-egress-gateway NODE_USE_ENV_PROXY=1
