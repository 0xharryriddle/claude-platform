#!/usr/bin/env bash
# Starts Postgres (and Jaeger), then runs `go test` in every module of the
# workspace with the infrastructure tests enabled. Extra args go to go test.
# Set AGENTS_DOCKER_TESTS=1 to also run the tests that start containers.
set -euo pipefail
cd "$(dirname "$0")/.."
docker compose up -d --wait postgres
export DATABASE_URL="${DATABASE_URL:-postgres://platform:platform@127.0.0.1:5432/platform}"
export GOTOOLCHAIN=local
status=0
for dir in $(go list -m -f '{{.Dir}}'); do
  (cd "$dir" && go test -p 2 ./... "$@") || status=1
done
exit $status
