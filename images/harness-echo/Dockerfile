# harness-echo: the reference harness for the Agent Runtime Contract, on the Go SDK
# (sdk/go/arc). Build context is the repository root, since the module replaces the SDK with
# its source:  docker build -f images/harness-echo/Dockerfile .
ARG BRIDGE_IMAGE=ghcr.io/intutic/arc-kagent-bridge:dev
FROM ${BRIDGE_IMAGE} AS bridge
FROM --platform=$BUILDPLATFORM golang:1.26 AS builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /workspace
COPY sdk/go/arc/ sdk/go/arc/
COPY images/harness-echo/ images/harness-echo/
WORKDIR /workspace/images/harness-echo
# Retry: proxy.golang.org drops a request now and then, and the harness matrix builds this around a hundred times a run.
RUN for i in 1 2 3 4; do go mod download && break; [ "$i" = 4 ] && exit 1; sleep $((i * 5)); done
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -o /harness-echo .
# The workspace the Go SDK keeps its tasks in (contract 0.3, §3a), owned by the harness's user.
RUN mkdir -p /out/workspace

FROM gcr.io/distroless/static:nonroot
WORKDIR /
COPY --from=builder /harness-echo .
COPY --from=builder --chown=65532:65532 /out/workspace /workspace
USER 65532:65532
EXPOSE 8080
# kagent 1.0 byo: the Harness runs `arc-kagent-bridge -- <this image's command>`.
COPY --from=bridge /arc-kagent-bridge /usr/local/bin/arc-kagent-bridge
ENTRYPOINT ["/harness-echo"]
