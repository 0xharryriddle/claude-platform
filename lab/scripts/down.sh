#!/usr/bin/env bash
# Stops and removes the lab.
set -euo pipefail
cd "$(dirname "$0")/.."
docker compose --profile web down --remove-orphans   # --profile web: also the Web UI container
