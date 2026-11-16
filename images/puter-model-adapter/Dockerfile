# puter-model-adapter: Puter's Ollama provider to the platform's model router (hack/puter).
FROM --platform=$BUILDPLATFORM golang:1.26 AS builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /workspace
COPY go.mod go.mod
COPY *.go ./
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -o puter-model-adapter .

FROM gcr.io/distroless/static:nonroot
WORKDIR /
COPY --from=builder /workspace/puter-model-adapter .
USER 65532:65532
EXPOSE 11434
ENTRYPOINT ["/puter-model-adapter"]
