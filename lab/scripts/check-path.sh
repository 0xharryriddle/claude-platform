#!/usr/bin/env bash
# Checks the whole path: client -> isp -> PoP router (ECMP) -> L4 (XDP) -> L7
# (TLS 1.3, HTTP/2) -> backend, with a streamed Messages API request.
set -euo pipefail
x() { docker exec "$@"; }
for i in $(seq 1 30); do   # wait for BGP and the L4 health checks
  x isp ip route show 10.100.0.1 | grep -q via && break; sleep 1
done
echo "pop-a-rtr: $(x pop-a-rtr ip route show 10.100.0.1 | tr -s ' \n\t' ' ')"
echo "isp:       $(x isp ip route show 10.100.0.1 | tr -s ' \n\t' ' ')"
body='{"model":"fake-model","max_tokens":5,"stream":true,"messages":[{"role":"user","content":"hi"}]}'
out=$(x client c""url -s --max-time 5 --cacert /certs/ca.pem -D - https://10.100.0.1/v1/messages \
  -H 'content-type: application/json' -d "$body" || true)
status=$(printf '%s' "$out" | head -1 | tr -d '\r' | sed 's/ *$//')
l7=$(printf '%s' "$out" | awk -F': ' 'tolower($1)=="x-l7"{print $2}' | tr -d '\r')
be=$(printf '%s' "$out" | awk -F': ' 'tolower($1)=="x-backend"{print $2}' | tr -d '\r')
echo "response: $status via $l7 -> $be"
[[ $status == "HTTP/2 200"* ]] && grep -q "event: message_stop" <<<"$out" && [[ -n $be ]] \
  || { echo "FAIL: no complete stream through the VIP" >&2; printf '%s\n' "$out" | head -20 >&2; exit 1; }
# A request body far larger than one packet (MSS against the 1480/1500 MTUs).
big=$(docker exec client edgeload --requests 1 --concurrency 1 --stream=false --body-bytes 200000 --max-tokens 5 --label big-body | head -1)
echo "200 KB body: $big"
[[ $big == *"ok=1 "* ]] || { echo "FAIL: large request body" >&2; exit 1; }
