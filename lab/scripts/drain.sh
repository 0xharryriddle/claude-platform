#!/usr/bin/env bash
# Measurement 4 — draining an L7 loses nothing. 100 streams run on PoP A;
# l7-a1 gets SIGTERM. Run 1: ~10 s streams, inside the 20 s window → no stream
# fails and new connections avoid l7-a1. Run 2: ~30 s streams → only l7-a1's
# streams are cut at the end of the window.
set -euo pipefail
cd "$(dirname "$0")/.."
. scripts/lib.sh
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
fail=0

drain_run() { # $1 label, $2 max_tokens
  docker compose up -d l7-a1 >/dev/null 2>&1
  wait_l7_up l4-a1 l7-a1
  wait_pop_a
  local since; since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  load "$tmp/$1" --requests 100 --concurrency 100 --max-tokens "$2" --label "$1"
  local pid=$!
  sleep 2
  docker kill -s TERM l7-a1 >/dev/null
  sleep 4   # past the 3 s drain delay: new connections must avoid l7-a1
  docker exec client edgeload --requests 0 --duration 3s --concurrency 5 --stream=false --max-tokens 1 \
    --label "$1-new" > "$tmp/$1-new" 2>&1
  wait "$pid"
  timeout 60 docker wait l7-a1 >/dev/null || true   # the drain ends when its streams do
  sed -n 1,3p "$tmp/$1"; record "$tmp/$1"; record "$tmp/$1-new"
  echo "  new connections during the drain: $(json "$tmp/$1-new" '.l7s')"
  docker logs --since "$since" l7-a1 2>&1 | grep "drain finished" | sed 's/^/  l7-a1: /' || true
  cut=$(docker logs --since "$since" l7-a1 2>&1 | sed -n 's/.*drain finished cut=\([0-9]*\).*/\1/p' | tail -1)
  [ "$(json "$tmp/$1-new" '.l7s["l7-a1"] // 0')" = 0 ] || { echo "FAIL: new requests reached l7-a1" >&2; fail=1; }
  docker compose up -d l7-a1 >/dev/null 2>&1
}

drain_run drain-short 500
b=$(json "$tmp/drain-short" '.broken + .http_errors + .conn_errors')
echo "drain (within window): failed=$b"
[ "$b" = 0 ] || { echo "FAIL: streams failed during the drain" >&2; fail=1; }

drain_run drain-long 1500
b=$(json "$tmp/drain-long" '.broken'); on=$(json "$tmp/drain-long" '.l7s["l7-a1"] // 0')
other=$(json "$tmp/drain-long" '[.broken_l7s | to_entries[] | select(.key != "l7-a1") | .value] | add // 0')
echo "drain (past window): broken=$b streams_on_l7-a1=$on broken_elsewhere=$other cut_logged=${cut:-?}"
[ "$b" = "$on" ] && [ "$other" = 0 ] && [ "${cut:-x}" = "$on" ] || { echo "FAIL: cut streams do not match l7-a1's" >&2; fail=1; }
exit $fail
