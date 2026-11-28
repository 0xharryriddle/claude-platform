#!/usr/bin/env bash
# Regenerates shared/platformpb (the Go client of the Messages API Layer's
# internal contract, api/proto/platform.proto). The output is committed.
set -euo pipefail
cd "$(dirname "$0")/.."
export GOTOOLCHAIN=local PATH="$(go env GOPATH)/bin:$PATH"
go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.10
go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.5.1
go run github.com/bufbuild/buf/cmd/buf@v1.57.2 generate
