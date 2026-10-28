# intutic-gates: Intutic's tool-call gates for a sandbox (GuardrailPolicy spec.intutic.toolGates,
# docs/guides/intutic.md), run as the sandbox's sidecar by agentidp-gates.mjs. Intutic's packages
# (@intutic/cli, @intutic/sync-daemon and @intutic/gate, MIT) are installed at the version package.json pins,
# hack/versions.env's INTUTIC_VERSION, from package-lock.json.
FROM node:24-bookworm-slim
WORKDIR /opt/agentidp-gates
COPY package.json package-lock.json ./
RUN npm ci --omit=dev --no-audit --no-fund && npm cache clean --force
COPY agentidp-gates.mjs ./
# The gates' workspace and home live in INTUTIC_GATES_DIR, the volume shared with the harness
# (a sandbox's emptyDir; the directory here gives a fresh Docker volume its owner).
RUN mkdir -p /var/run/intutic /var/run/intutic-events && chown 65532:65532 /var/run/intutic /var/run/intutic-events
USER 65532:65532
ENV INTUTIC_GATES_DIR=/var/run/intutic INTUTIC_SOPS_DIR=/etc/intutic-sops LOG_LEVEL=warn
ENTRYPOINT ["node", "/opt/agentidp-gates/agentidp-gates.mjs"]
