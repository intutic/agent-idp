# Build the console (row 5): a static Preact app the manager embeds and serves at /console/.
FROM --platform=$BUILDPLATFORM node:22-alpine AS console
WORKDIR /console
COPY console/package.json console/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY console/ ./
RUN npm run build

# Build the manager binary
# Cross-compiles on the build platform (CGO off): a linux/amd64 image built on an arm64 host
# runs the Go toolchain natively instead of under emulation.
FROM --platform=$BUILDPLATFORM golang:1.26 AS builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace
# Copy the Go Modules manifests
COPY go.mod go.mod
COPY go.sum go.sum
# cache deps before building and copying source so that we don't need to re-download as much
# and so that source changes don't invalidate our downloaded layer
# Retry: proxy.golang.org drops a request now and then, and the harness matrix builds this around a hundred times a run.
RUN for i in 1 2 3 4; do go mod download && break; [ "$i" = 4 ] && exit 1; sleep $((i * 5)); done

# Copy the Go source (relies on .dockerignore to filter)
COPY . .
# The built console replaces the committed placeholder before go:embed picks it up.
COPY --from=console /internal/apiserver/console/dist/ internal/apiserver/console/dist/

# Build
# the GOARCH has no default value to allow the binary to be built according to the host where the command
# was called. For example, if we call make docker-build in a local env which has the Apple Silicon M1 SO
# the docker BUILDPLATFORM arg will be linux/arm64 when for Apple x86 it will be linux/amd64. Therefore,
# by leaving it empty we can ensure that the container and binary shipped on it will have the same platform.
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -o manager cmd/main.go

# Use distroless as minimal base image to package the manager binary
# Refer to https://github.com/GoogleContainerTools/distroless for more details
FROM gcr.io/distroless/static:nonroot
WORKDIR /
COPY --from=builder /workspace/manager .
USER 65532:65532

ENTRYPOINT ["/manager"]
