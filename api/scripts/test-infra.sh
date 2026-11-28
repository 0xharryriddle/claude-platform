#!/usr/bin/env bash
# Starts Redis and Postgres, then runs `cargo test` with the infrastructure tests enabled.
# Extra arguments go to cargo test, e.g. ./scripts/test-infra.sh -p auth
set -euo pipefail
cd "$(dirname "$0")/.."
docker compose up -d --wait
export DATABASE_URL="${DATABASE_URL:-postgres://platform:platform@127.0.0.1:5432/platform}"
export REDIS_URL="${REDIS_URL:-redis://127.0.0.1:6379}"
if [[ $# -eq 0 ]]; then set -- --workspace; fi
cargo test "$@"
