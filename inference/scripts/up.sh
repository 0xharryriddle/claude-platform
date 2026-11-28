#!/usr/bin/env bash
# Starts a local cluster: prefill :7100, decode :7200 and :7201, gateway :7000.
# Extra flags are passed to every process, e.g.:
#   ./scripts/up.sh --fake-model
#   ./scripts/up.sh --attn paged --kv-blocks 256
# Ctrl-C stops everything.
set -euo pipefail
cd "$(dirname "$0")/.."
cargo build --release --quiet
BIN=target/release/inference

pids=()
cleanup() { kill "${pids[@]}" 2>/dev/null || true; wait 2>/dev/null || true; }
trap cleanup EXIT INT TERM

"$BIN" --role prefill --listen 127.0.0.1:7100 "$@" & pids+=($!)
"$BIN" --role decode --listen 127.0.0.1:7200 "$@" & pids+=($!)
"$BIN" --role decode --listen 127.0.0.1:7201 "$@" & pids+=($!)
sleep 1
"$BIN" --role gateway --listen 127.0.0.1:7000 \
  --nodes 127.0.0.1:7200,127.0.0.1:7201 --prefill-addr 127.0.0.1:7100 "$@" & pids+=($!)

echo "cluster up: gateway 127.0.0.1:7000 (Ctrl-C to stop)"
echo "bench:  $BIN --role bench --nodes 127.0.0.1:7200,127.0.0.1:7201 $*"
wait
