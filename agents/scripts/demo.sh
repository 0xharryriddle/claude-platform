#!/usr/bin/env bash
# Runs the demo task against a running ./scripts/up.sh: creates a session,
# sends one message, streams its events until the turn ends, then lists the
# issues fakeapi received.
set -euo pipefail
cd "$(dirname "$0")/.."
source bin/dev-keys.env
API=http://127.0.0.1:8200
H=(-H "x-api-key: $AGENTS_API_KEY" -H 'content-type: application/json')

SID=$(curl -fsS "${H[@]}" $API/v1/sessions -d '{
  "system": "You are a careful engineer. Use the tools.",
  "tools": ["bash", "read_file", "write_file", "http_request"],
  "integrations": ["fakeapi"],
  "allow": ["POST fakeapi.local/repos/*/issues"]}' | jq -r .id)
echo "session $SID"
curl -fsS "${H[@]}" $API/v1/sessions/$SID/messages \
  -d '{"content": "Write a report script, run it, and file the result as an issue."}' >/dev/null

# Prints "seq TYPE payload" per event; returns at the end of the turn.
while IFS= read -r line; do
  case $line in
    id:*) id=${line#id: } ;;
    event:*) ev=${line#event: } ;;
    data:*) [[ $ev == ping ]] && continue
            printf '%3s %-16s %s\n' "$id" "$ev" "$(cut -c1-110 <<<"${line#data: }")"
            [[ $ev == ASSISTANT_DONE || $ev == FAILED || $ev == CANCELLED ]] && break ;;
  esac
done < <(curl -sN "${H[@]}" $API/v1/sessions/$SID/events)
echo
echo "fakeapi issues:"
curl -fsS http://127.0.0.1:8310/_issues | jq -c '.[] | {number, repo, title, auth: (.auth_token[0:9] + "…")}'
