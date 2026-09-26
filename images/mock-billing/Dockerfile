# mock-billing: OpenMeter/Lago-shaped billing test double for kind/CI e2e (no vendor accounts).
FROM --platform=$BUILDPLATFORM golang:1.26 AS builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /workspace
COPY go.mod go.mod
COPY main.go main.go
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -o mock-billing main.go

FROM gcr.io/distroless/static:nonroot
WORKDIR /
COPY --from=builder /workspace/mock-billing .
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/mock-billing"]
