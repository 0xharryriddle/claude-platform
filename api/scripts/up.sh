#!/usr/bin/env bash
# Starts the whole platform locally:
#   Redis + Postgres (docker compose), the Inference Layer (gateway :7000 + one
#   decode node :7200), and the Messages API services: auth :8101,
#   ratelimit :8102, safety :8103, messages :8080, billing relay.
# Seeds org "demo" (and a 1-RPM org "tiny") and prints their API keys.
# Usage: ./scripts/up.sh [--real-model]     Ctrl-C stops everything.
set -euo pipefail
cd "$(dirname "$0")/.."
ROOT="$(cd .. && pwd)"
MODEL_DIR="$ROOT/inference/models/smollm2-135m"
MODEL_FLAG=(--fake-model)
if [[ "${1:-}" == "--real-model" ]]; then MODEL_FLAG=(); fi

docker compose up -d --wait
cargo build --release -q --workspace
(cd "$ROOT/inference" && cargo build --release -q)
BIN=target/release
INF="$ROOT/inference/target/release/inference"

pids=()
cleanup() { kill "${pids[@]}" 2>/dev/null || true; wait 2>/dev/null || true; }
trap cleanup EXIT INT TERM
wait_port() { for _ in $(seq 1 120); do (echo >"/dev/tcp/127.0.0.1/$1") 2>/dev/null && return; sleep 0.5; done; echo "port $1 never opened" >&2; exit 1; }

RAYON_NUM_THREADS=4 "$INF" --role decode --listen 127.0.0.1:7200 --model-dir "$MODEL_DIR" "${MODEL_FLAG[@]}" & pids+=($!)
wait_port 7200
"$INF" --role gateway --listen 127.0.0.1:7000 --nodes 127.0.0.1:7200 --model-dir "$MODEL_DIR" "${MODEL_FLAG[@]}" & pids+=($!)
"$BIN/auth" serve & pids+=($!)
"$BIN/ratelimit" serve & pids+=($!)
"$BIN/safety" serve & pids+=($!)
wait_port 8101; wait_port 8102; wait_port 8103; wait_port 7000
"$BIN/messages" serve --tokenizer "$MODEL_DIR/tokenizer.json" & pids+=($!)
wait_port 8080
"$BIN/billing" relay & pids+=($!)

"$BIN/auth" create-org --id demo --name Demo --rpm 60 --input-tpm 100000 --output-tpm 20000
"$BIN/auth" create-org --id tiny --name Tiny --rpm 1 --input-tpm 100000 --output-tpm 20000
KEY="$("$BIN/auth" create-key --org demo)"
TINY="$("$BIN/auth" create-key --org tiny)"
cat > target/dev-keys.env <<KEYS
export PLATFORM_API_KEY=$KEY
export PLATFORM_TINY_KEY=$TINY
KEYS
echo
echo "platform up: http://127.0.0.1:8080/v1/messages (Ctrl-C to stop)"
echo "keys written to api/target/dev-keys.env:  source target/dev-keys.env"
wait
