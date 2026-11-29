#!/usr/bin/env bash
# Runs Go tests that need CAP_BPF/CAP_NET_ADMIN (XDP via BPF_PROG_TEST_RUN)
# inside a privileged container in Docker Desktop's VM. Usage: test-priv.sh [packages...]
set -euo pipefail
root=$(cd "$(dirname "$0")/../.." && pwd)
docker build -q --target toolchain -t edge-toolchain -f "$root/edge/Dockerfile" "$root" >/dev/null
docker run --rm --privileged -e EDGE_DOCKER_TESTS=1 -e GOFLAGS=-p=2 \
  -v "$root/edge:/src" -v edge-gomod:/go/pkg/mod -v edge-gocache:/root/.cache/go-build \
  -w /src edge-toolchain go test "${@:-./...}"
