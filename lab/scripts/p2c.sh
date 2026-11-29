#!/usr/bin/env bash
# Measurement 6 — P2C. backend-3 streams 5x slower (100 ms per token against
# 20 ms). For each policy, PoP A's L7s are restarted with it and the same load
# runs. P2C balances in-flight requests, so the slow backend (whose requests
# stay in flight 5x longer) gets a smaller share, and mean latency drops.
set -euo pipefail
cd "$(dirname "$0")/.."
. scripts/lib.sh
tmp=$(mktemp -d)
delay() { docker exec "$1" c""url -s -X POST localhost:8000/_admin -d "{\"token_delay_ms\":$2}"; }
restore() { delay backend-3 20; docker compose up -d l7-a1 l7-a2 l7-a3 >/dev/null 2>&1; rm -rf "$tmp"; }
trap restore EXIT
delay backend-3 100
printf "%-12s %8s %10s %10s %10s\n" policy slow% mean_ms p50_ms p99_ms
for p in random round-robin least p2c; do
  echo "[$(date +%T)] $p: restarting L7s" >&2
  POLICY=$p docker compose up -d l7-a1 l7-a2 l7-a3 >/dev/null 2>&1
  for n in l7-a1 l7-a2 l7-a3; do wait_l7_up l4-a1 $n; wait_l7_up l4-a2 $n; done
  wait_pop_a
  echo "[$(date +%T)] $p: load" >&2
  docker exec client edgeload --concurrency 30 --requests 600 --max-tokens 10 --label "p2c-$p" > "$tmp/$p" 2>&1
  record "$tmp/$p"
  printf "%-12s %8s %10s %10s %10s\n" "$p" \
    "$(json "$tmp/$p" '(.backends["backend-3"] // 0) / (.ok + .http_errors + .broken + .conn_errors) * 100 | floor')" \
    "$(json "$tmp/$p" '.total_mean_ms | floor')" "$(json "$tmp/$p" '.total_p50_ms | floor')" "$(json "$tmp/$p" '.total_p99_ms | floor')"
done
for p in random round-robin least p2c; do
  [ "$(json "$tmp/$p" '.conn_errors + .broken + .http_errors')" = 0 ] || { echo "FAIL: $p had failed requests" >&2; exit 1; }
done
slow() { json "$tmp/$1" '(.backends["backend-3"] // 0) / .ok * 100'; }
mean() { json "$tmp/$1" '.total_mean_ms'; }
awk -v p="$(slow p2c)" -v r="$(slow random)" -v pm="$(mean p2c)" -v rm="$(mean random)" -v rr="$(mean round-robin)" \
  'BEGIN{exit !(p < r/2 && pm < rm && pm < rr)}' \
  || { echo "FAIL: p2c did not beat random and round-robin" >&2; exit 1; }
echo "p2c: PASS"
