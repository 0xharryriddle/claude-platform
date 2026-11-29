#!/usr/bin/env bash
# Measurement 5 — Direct Server Return. Large streamed responses; L4 counts
# only the client → server direction, L7 counts the response bytes it sent.
set -euo pipefail
cd "$(dirname "$0")/.."
. scripts/lib.sh
tmp=$(mktemp -d)
speed() { for b in backend-1 backend-2 backend-3; do docker exec $b c""url -s -X POST localhost:8000/_admin -d "{\"token_delay_ms\":$1}"; done; }
trap 'speed 20; rm -rf "$tmp"' EXIT
speed 0
wait_pop_a
sum() { local s=0; for n in $1; do s=$((s + $(metric "$n" "$2" "$3"))); done; echo $s; }
l4_0=$(sum "l4-a1 l4-a2" 9900 edge_l4_backend_bytes_total); l7_0=$(sum "l7-a1 l7-a2 l7-a3" 9901 edge_l7_response_bytes_total)
docker exec client edgeload --requests 20 --concurrency 20 --max-tokens 2000 --label dsr > "$tmp/dsr" 2>&1
l4=$(( $(sum "l4-a1 l4-a2" 9900 edge_l4_backend_bytes_total) - l4_0 ))
l7=$(( $(sum "l7-a1 l7-a2 l7-a3" 9901 edge_l7_response_bytes_total) - l7_0 ))
sed -n 1p "$tmp/dsr"
pct=$(awk -v a="$l4" -v b="$l7" 'BEGIN{if (b > 0) printf "%.2f", 100*a/b; else print 0}')
echo "dsr: l4_bytes=$l4 l7_response_bytes=$l7 ratio=${pct}%"
echo "{\"measurement\":\"dsr\",\"l4_bytes\":$l4,\"l7_response_bytes\":$l7,\"ratio_pct\":$pct}" >> results.jsonl
[ "$l4" -gt 0 ] && [ "$l7" -gt 0 ] || { echo "FAIL: no bytes counted on PoP A" >&2; exit 1; }
awk -v p="$pct" 'BEGIN{exit !(p < 10)}' || { echo "FAIL: L4 saw ${pct}% of the response bytes" >&2; exit 1; }
