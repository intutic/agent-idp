# harness-openclaw: OpenClaw (openclaw, MIT), an Agent Client Protocol agent (`openclaw acp`, a
# bridge to its Gateway) on an OpenAI-compatible model, on the ACP family's base image. Build
# context is images/:
#   docker build -f images/harness-openclaw/Dockerfile --build-arg OPENCLAW_VERSION=2026.10.7 images
ARG ACP_BASE_IMAGE=ghcr.io/intutic/harness-acp-base:dev
FROM ${ACP_BASE_IMAGE}
ARG OPENCLAW_VERSION
USER root
RUN --mount=type=bind,from=node:24-bookworm-slim,source=/usr/local/lib/node_modules/npm,target=/usr/local/lib/node_modules/npm \
    npm install -g "openclaw@${OPENCLAW_VERSION}" && npm cache clean --force
# OpenClaw's config, rendered per conversation: its Gateway local, on loopback, on a port of the
# conversation's own (the sandbox's network reaches nothing else of it); the platform's model as an
# OpenAI-compatible provider; the bound tools as its one MCP server (the ACP bridge refuses
# session/new's), offered to the model up front (no Tool Search or Code Mode, which would hide
# them behind a discovery step); no catalog refresh, update checks or telemetry (the sandbox has
# no route out).
COPY harness-openclaw/openclaw.json.tmpl /etc/agentidp/openclaw.json.tmpl
USER 65532:65532
# A Gateway that will not start on its state (status 1, nothing said, on its first start after a
# restart, seen on CI only) has ~/.openclaw moved aside and starts on fresh state, the conversation
# so far in its next prompt (ACP_PRESTART_STATE).
# The Gateway binds its port before its agent is prepared (a prompt then is refused UNAVAILABLE,
# most often after a restart, while it inspects its agent database): /startupz says when startup,
# that inspection included, has settled, and /readyz when it serves.
# Each conversation's Gateway holds a gigabyte and more: two are kept running, a third stopping the
# least recently used idle one, which resumes its session when its conversation comes back
# (ACP_MAX_LIVE).
ENV ACP_PRESTART="openclaw gateway run --port {port} --bind loopback --auth none" \
    ACP_PRESTART_READY="http://127.0.0.1:{port}/startupz http://127.0.0.1:{port}/readyz" \
    ACP_COMMAND="openclaw acp --url ws://127.0.0.1:{port} --no-prefix-cwd" ACP_MCP=config \
    ACP_SYSTEM_FILE=AGENTS.md ACP_HARNESS_NAME=harness-openclaw \
    ACP_PRESTART_STATE=~/.openclaw ACP_MAX_LIVE=2 \
    ACP_CONFIG_TEMPLATE=/etc/agentidp/openclaw.json.tmpl ACP_CONFIG_PATH=~/.openclaw/openclaw.json
