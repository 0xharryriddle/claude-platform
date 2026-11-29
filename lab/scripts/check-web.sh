#!/usr/bin/env bash
# Checks the Client Web UI's BFF in the lab (compose profile `web`): one
# streamed request to the `edge` target must cross the VIP and come back with
# the L7 and backend names and the BFF's Server-Timing.
set -euo pipefail
body='{"model":"fake-model","max_tokens":5,"stream":true,"messages":[{"role":"user","content":"hi"}]}'
out=$(c""url -s --max-time 10 -D - 'http://127.0.0.1:8090/api/messages?target=edge' \
  -H 'content-type: application/json' -d "$body") \
  || { echo "FAIL: the BFF is not reachable on 127.0.0.1:8090" >&2; exit 1; }
hdr() { printf '%s' "$out" | awk -F': ' -v k="$1" 'tolower($1) == k {print $2}' | tr -d '\r'; }
status=$(printf '%s' "$out" | head -1 | tr -d '\r' | sed 's/ *$//')
echo "status:        $status"
echo "x-l7:          $(hdr x-l7)"
echo "x-backend:     $(hdr x-backend)"
echo "server-timing: $(hdr server-timing)"
[[ $status == "HTTP/1.1 200"* && -n $(hdr x-l7) && -n $(hdr x-backend) && -n $(hdr server-timing) ]] \
  && grep -q "event: message_stop" <<<"$out" \
  || { echo "FAIL: no complete stream through the edge target" >&2; printf '%s\n' "$out" | head -20 >&2; exit 1; }
echo "PASS"
