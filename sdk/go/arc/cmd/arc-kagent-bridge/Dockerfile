# arc-kagent-bridge: the kagent 1.0 byo entrypoint every harness image carries
# (/usr/local/bin/arc-kagent-bridge). Built once, then copied into each harness image
# (hack/build-harness-images.sh passes it as BRIDGE_IMAGE). Build context is the repository
# root:  docker build -f sdk/go/arc/cmd/arc-kagent-bridge/Dockerfile .
FROM --platform=$BUILDPLATFORM golang:1.27 AS builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /workspace/sdk/go/arc/cmd/arc-kagent-bridge
COPY sdk/go/arc/cmd/arc-kagent-bridge/go.mod sdk/go/arc/cmd/arc-kagent-bridge/go.sum ./
# Retry: proxy.golang.org drops a request now and then, and the harness matrix builds this around a hundred times a run.
RUN for i in 1 2 3 4; do go mod download && break; [ "$i" = 4 ] && exit 1; sleep $((i * 5)); done
COPY sdk/go/arc/cmd/arc-kagent-bridge/ ./
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -o /arc-kagent-bridge .

FROM scratch
COPY --from=builder /arc-kagent-bridge /arc-kagent-bridge
