#!/usr/bin/env bash
# Crash recovery demo against a running ./scripts/up.sh: runs the demo task,
# kills agentd (SIGKILL) as soon as the http_request TOOL_INTENT is logged,
# lets the supervisor restart it, and checks the turn still ends with exactly
# one new issue in fakeapi (the re-run reuses the Idempotency-Key).
set -euo pipefail
cd "$(dirname "$0")/.."
source bin/dev-keys.env
API=http://127.0.0.1:8200
H=(-H "x-api-key: $AGENTS_API_KEY" -H 'content-type: application/json')
before=$(curl -fsS http://127.0.0.1:8310/_issues | jq length)

SID=$(curl -fsS "${H[@]}" $API/v1/sessions -d '{
  "tools": ["bash", "read_file", "write_file", "http_request"],
  "integrations": ["fakeapi"], "allow": ["POST fakeapi.local/repos/*/issues"]}' | jq -r .id)
curl -fsS "${H[@]}" $API/v1/sessions/$SID/messages -d '{"content": "Write a report script, run it, and file the result as an issue."}' >/dev/null
echo "session $SID"

# Follow the stream; kill agentd the moment the http_request intent is logged
# (fakeapi takes 2 s to answer, so the request is still in flight).
ev=""
while IFS= read -r line; do
  [[ $line == "event: TOOL_INTENT" ]] && { intent=1; continue; }
  if [[ ${intent:-0} == 1 && $line == data:* ]]; then
    intent=0
    [[ $line == *'"http_request"'* ]] && { ev=$line; break; }
  fi
done < <(curl -sN --max-time 60 "${H[@]}" $API/v1/sessions/$SID/events)
[[ -n $ev ]] || { echo "no http_request intent seen" >&2; exit 1; }
kill -9 "$(cat bin/agentd.pid)"
echo "killed agentd after: $ev"

end=""
for _ in $(seq 1 60); do
  sleep 1
  end=$(curl -sN --max-time 2 "${H[@]}" $API/v1/sessions/$SID/events 2>/dev/null | grep -oE '^event: (ASSISTANT_DONE|FAILED|CANCELLED)' | head -1 || true)
  [[ -n $end ]] && break
done
echo "  seq type             epoch (a new epoch = the worker that took over)"
docker exec platform-postgres-1 psql -U platform -tAF' ' -c \
  "SELECT seq, rpad(type, 16), epoch FROM agents.events WHERE session_id = '$SID' ORDER BY seq" | sed 's/^/  /'
after=$(curl -fsS http://127.0.0.1:8310/_issues | jq length)
echo "turn ended with: ${end:-nothing}; new issues: $((after - before))"
[[ $end == "event: ASSISTANT_DONE" && $((after - before)) -eq 1 ]]
