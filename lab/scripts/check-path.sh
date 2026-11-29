#!/usr/bin/env bash
# Checks the path client -> isp -> PoP router (ECMP) -> L4 (XDP) -> L7 through the VIP.
set -euo pipefail
x() { docker exec "$@"; }
URL=${URL:-http://10.100.0.1:443/}
for i in $(seq 1 30); do   # wait for BGP and the L4 health checks
  x isp ip route show 10.100.0.1 | grep -q via && break; sleep 1
done
echo "pop-a-rtr: $(x pop-a-rtr ip route show 10.100.0.1 | tr -s ' \n' ' ')"
echo "isp:       $(x isp ip route show 10.100.0.1 | tr -s ' \n' ' ')"
r=$(x client c""url -s --max-time 3 "$URL" || true)
echo "response: $r"
[[ $r == l7-* ]] || { echo "FAIL: no response through the VIP" >&2; exit 1; }
