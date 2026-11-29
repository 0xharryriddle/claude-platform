#!/bin/sh
# Starts the BFF in the lab: a route to the anycast VIP through the isp, and
# only the targets whose key variable is set (so `direct` is skipped when no
# PLATFORM_API_KEY was given).
set -eu
if [ -n "${ROUTE_VIA:-}" ]; then
  ip route replace 10.100.0.0/16 via "$ROUTE_VIA"
fi
jq '.targets |= map(select((.key_env // "") == "" or (env[.key_env] // "") != ""))' /targets.json > /tmp/targets.json
for name in $(jq -r '.targets[].name' /targets.json); do
  if jq -e --arg n "$name" '.targets[] | select(.name == $n)' /tmp/targets.json > /dev/null; then
    echo "target $name: enabled"
  else
    echo "target $name: skipped (its key variable is not set)"
  fi
done
exec /bff --listen 0.0.0.0:8090 --targets /tmp/targets.json
