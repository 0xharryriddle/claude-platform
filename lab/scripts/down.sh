#!/usr/bin/env bash
# Stops and removes the lab.
set -euo pipefail
cd "$(dirname "$0")/.."
docker compose down --remove-orphans
