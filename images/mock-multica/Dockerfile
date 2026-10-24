# mock-multica: a Multica server's runtime (daemon) API for kind/CI e2e, written from
# docs/ecosystem/multica-runtime-protocol.md only (see docs/ecosystem/multica.md). No Multica code.
FROM --platform=$BUILDPLATFORM golang:1.26 AS builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /workspace
COPY go.mod go.mod
COPY main.go main.go
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -o mock-multica main.go

FROM gcr.io/distroless/static:nonroot
WORKDIR /
COPY --from=builder /workspace/mock-multica .
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/mock-multica"]
