#!/usr/bin/env bash
# Regenerates pkg/substrate/ateapipb (Agent Substrate's Control API client, substrate.ateapi.v1)
# from third_party/proto/substrate/ateapi/v1/ateapi.proto, copied unchanged from
# agent-substrate/substrate at SUBSTRATE_VERSION (hack/versions.env). Importing go.ate.dev/substrate
# instead would raise this module's Go version to Substrate's.
# Needs protoc and bin/protoc-gen-go + bin/protoc-gen-go-grpc (go install from the versions in go.mod).
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${ROOT_DIR}"
PKG=github.com/intutic/agent-idp/pkg/substrate/ateapipb
F=substrate/ateapi/v1/ateapi.proto
mkdir -p pkg/substrate/ateapipb
PATH="${ROOT_DIR}/bin:${PATH}" protoc \
  -I third_party/proto \
  --go_out=pkg/substrate/ateapipb --go_opt=paths=source_relative --go_opt="M${F}=${PKG};ateapipb" \
  --go-grpc_out=pkg/substrate/ateapipb --go-grpc_opt=paths=source_relative --go-grpc_opt="M${F}=${PKG};ateapipb" \
  "${F}"
# paths=source_relative nests the output under substrate/ateapi/v1/; flatten into the package dir.
mv pkg/substrate/ateapipb/substrate/ateapi/v1/*.pb.go pkg/substrate/ateapipb/
rm -rf pkg/substrate/ateapipb/substrate
gofmt -w pkg/substrate/ateapipb/*.pb.go
ls pkg/substrate/ateapipb
