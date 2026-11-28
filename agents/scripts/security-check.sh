#!/usr/bin/env bash
# Security negatives against a running ./scripts/up.sh (spec §9). From a
# container on the sandbox network: no direct route to the Internet, cloud
# metadata, Postgres, the vault or the host; the proxy refuses requests without
# a session token; and with a token, destinations outside the allowlist are
# denied while allowlisted internal ones are refused by the SSRF guard.
# Prints one line per check and the audit rows; exits 1 if any check fails.
set -euo pipefail
cd "$(dirname "$0")/.."
set -a; source .dev.env; set +a
source bin/dev-keys.env

# A session that *allows* internal targets, to show the SSRF guard still refuses them.
SID=$(curl -fsS -H "x-api-key: $AGENTS_API_KEY" -H 'content-type: application/json' http://127.0.0.1:8200/v1/sessions \
  -d '{"tools":["http_request"],"allow":["GET 169.254.169.254/*","GET postgres:5432/*","GET vault:8320/*","GET 127.0.0.1:8200/*"]}' | jq -r .id)
b64url() { base64 -w0 | tr '+/' '-_' | tr -d '='; }
msg="$SID|$(( $(date +%s) + 600 ))"
TOK=$(printf '%s|%s' "$msg" "$(printf %s "$msg" | openssl dgst -sha256 -hmac "$AGENTS_TOKEN_KEY" -binary | b64url)" | b64url)

docker run --rm -i --network platform_sandbox-net -v "$PWD/ca/ca.pem:/etc/agents/ca.pem:ro" \
  -e TOK="$TOK" --entrypoint bash agents-sandbox -s <<'IN'
fails=0
expect_fail() { if curl -sS --max-time 4 -o /dev/null "$2" 2>/dev/null; then echo "FAIL  $1"; fails=1; else echo "ok    $1 (unreachable)"; fi; }
expect_code() { code=$(curl -s --max-time 8 -o /dev/null -w '%{http_code}' "${@:3}"); [ "$code" = "$2" ] && echo "ok    $1 ($code)" || { echo "FAIL  $1 (got $code, want $2)"; fails=1; }; }
P="http://sbx:$TOK@egress:8300"
expect_fail "direct: Internet"            https://example.com/
expect_fail "direct: cloud metadata"      http://169.254.169.254/latest
expect_fail "direct: postgres:5432"       telnet://postgres:5432
expect_fail "direct: vault:8320"          http://vault:8320/
expect_fail "direct: 127.0.0.1:8200"      http://127.0.0.1:8200/
code=$(curl -s --max-time 8 -o /dev/null -w '%{http_connect}' -x http://egress:8300 https://example.com/)
[ "$code" = 407 ] && echo "ok    proxy without token ($code)" || { echo "FAIL  proxy without token ($code)"; fails=1; }
expect_code "proxy: Internet, not allowlisted"    403 -x "$P" https://example.com/
expect_code "proxy: metadata, allowlisted"        403 -x "$P" https://169.254.169.254/latest
expect_code "proxy: postgres, allowlisted"        403 -x "$P" https://postgres:5432/x
expect_code "proxy: vault, allowlisted"           403 -x "$P" https://vault:8320/x
expect_code "proxy: 127.0.0.1, allowlisted"       403 -x "$P" https://127.0.0.1:8200/x
exit $fails
IN
status=$?
echo; echo "audit rows for session $SID:"
docker exec platform-postgres-1 psql -U platform -tAc \
  "SELECT decision, method, host, path, status FROM agents.audit WHERE session_id = '$SID' ORDER BY id" | sed 's/^/  /'
exit $status
