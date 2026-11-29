#!/usr/bin/env bash
# Regenerates the bpf2go bindings for xdp.c inside the toolchain image.
set -euo pipefail
root=$(cd "$(dirname "$0")/../.." && pwd)
docker build -q --target toolchain -t edge-toolchain -f "$root/edge/Dockerfile" "$root" >/dev/null
docker run --rm -u "$(id -u):$(id -g)" -e HOME=/tmp -e GOCACHE=/tmp/gocache -e GOMODCACHE=/tmp/gomod \
  -v "$root/edge:/src" -w /src edge-toolchain go generate ./l4/
