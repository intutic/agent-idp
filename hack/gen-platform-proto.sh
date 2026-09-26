#!/usr/bin/env bash
# Regenerates pkg/platformpb (the platform API's gRPC/Connect service, internal/apiserver/grpc.go)
# from proto/agentidp/platform/v1/platform.proto. Needs protoc and bin/protoc-gen-go +
# bin/protoc-gen-connect-go (make proto installs both at the versions in go.mod).
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${ROOT_DIR}"
PATH="${ROOT_DIR}/bin:${PATH}" protoc \
  -I proto \
  --go_out=. --go_opt=module=github.com/intutic/agent-idp \
  --connect-go_out=. --connect-go_opt=module=github.com/intutic/agent-idp \
  agentidp/platform/v1/platform.proto
gofmt -w pkg/platformpb
ls pkg/platformpb pkg/platformpb/platformpbconnect
