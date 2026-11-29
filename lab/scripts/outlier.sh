#!/usr/bin/env bash
# Measurement 7 — outlier ejection. backend-2 answers every request with 500;
# each L7 ejects it after 5 consecutive failures. Reports the client-visible
# error rate and when each L7 ejected it.
set -euo pipefail
cd "$(dirname "$0")/.."
admin() { docker exec backend-2 c""url -s -X POST localhost:8000/_admin -d "$1"; }
admin '{"error_rate":1}'
trap 'admin "{\"error_rate\":0}"' EXIT
since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
out=$(docker exec client edgeload --requests 600 --concurrency 10 --max-tokens 5 --label outlier)
echo "$out" | head -3
line=$(echo "$out" | tail -1)
echo "$line" >> results.jsonl
for n in l7-a1 l7-a2 l7-a3 l7-b1 l7-b2; do
  e=$(docker logs --since "$since" "$n" 2>&1 | grep -c "backend ejected" || true)
  echo "  $n: ejections=$e"
done
errs=$(jq '.http_errors' <<<"$line"); total=$(jq '.ok + .http_errors + .broken + .conn_errors' <<<"$line")
rate=$(awk -v e="$errs" -v t="$total" 'BEGIN{printf "%.2f", 100*e/t}')
echo "outlier: errors=$errs/$total (${rate}%)"
awk -v r="$rate" 'BEGIN{exit !(r < 5)}' || { echo "FAIL: error rate ${rate}% >= 5%" >&2; exit 1; }
