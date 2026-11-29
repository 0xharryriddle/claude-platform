#!/usr/bin/env bash
# Measurement 3 — L4 changes and broken flows.
# (a) l4-a2 leaves the ECMP group mid-stream: its flows reach l4-a1, which
#     computes the same table → no stream breaks.
# (b) l7-a3 dies with the flow table off: Maglev breaks only l7-a3's streams
#     (about 1/3); modulo hashing also remaps half of the other flows (about 2/3).
set -euo pipefail
cd "$(dirname "$0")/.."
. scripts/lib.sh
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
fail=0

wait_pop_a
load "$tmp/a" --requests 50 --concurrency 50 --max-tokens 750 --label l4-leaves
pid=$!; sleep 3
docker exec l4-a2 birdc disable vip >/dev/null
wait "$pid"; docker exec l4-a2 birdc enable vip >/dev/null
sed -n 1p "$tmp/a"; record "$tmp/a"
a=$(json "$tmp/a" '.broken + .conn_errors')
echo "l4-churn (a) l4-a2 left: broken=$a"
[ "$a" = 0 ] || { echo "FAIL: flows broke when an L4 left" >&2; fail=1; }

for mode in maglev modulo; do
  HASH=$mode LRU=false docker compose up -d l4-a1 l4-a2 >/dev/null 2>&1
  for n in l7-a1 l7-a2 l7-a3; do wait_l7_up l4-a1 $n; wait_l7_up l4-a2 $n; done
  wait_pop_a
  load "$tmp/$mode" --requests 90 --concurrency 90 --max-tokens 750 --label "l7-dies-$mode"
  pid=$!; sleep 3
  docker kill l7-a3 >/dev/null
  wait "$pid"
  docker compose up -d l7-a3 >/dev/null 2>&1
  sed -n 1,3p "$tmp/$mode"; record "$tmp/$mode"
  frac=$(json "$tmp/$mode" '(.broken + .conn_errors) / 90 * 100 | floor')
  echo "l4-churn (b) $mode: broken=${frac}% of 90 streams"
  if [ $mode = maglev ]; then [ "$frac" -le 45 ] || { echo "FAIL: maglev broke ${frac}%" >&2; fail=1; }
  else [ "$frac" -ge 50 ] || { echo "FAIL: modulo broke only ${frac}%" >&2; fail=1; }; fi
done
docker compose up -d l4-a1 l4-a2 >/dev/null 2>&1   # back to maglev with the flow table
for n in l7-a1 l7-a2 l7-a3; do wait_l7_up l4-a1 $n; done
exit $fail
