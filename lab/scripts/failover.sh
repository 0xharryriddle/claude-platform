#!/usr/bin/env bash
# Measurement 2 — anycast failover. Probes the VIP at ~20/s from the client,
# black-holes pop-a-rtr (iptables DROP on every chain: links stay up, no
# graceful withdraw, so only the BGP hold timer or BFD notices) and reports the gap
# until requests succeed through PoP B. Run after up.sh, or up.sh --bfd.
set -euo pipefail
cd "$(dirname "$0")/.."
URL=${URL:-https://10.100.0.1/v1/models}
CURL_ARGS=${CURL_ARGS:---cacert /certs/ca.pem}
# Precondition: the isp routes the VIP through PoP A.
for _ in $(seq 1 60); do docker exec isp ip route show 10.100.0.1 | grep -q 10.0.1.3 && break; sleep 1; done
docker exec isp ip route show 10.100.0.1 | grep -q 10.0.1.3 || { echo "FAIL: isp does not route the VIP via PoP A" >&2; exit 1; }
bfd=$(docker exec isp sh -c 'grep -c "bfd on" /etc/bird.conf' || true)
[ "$bfd" -gt 0 ] && bfd=1 || bfd=0

docker exec -i client sh -c 'cat > /tmp/probe-loop; chmod +x /tmp/probe-loop' <<PROBE
#!/bin/sh
while :; do
  t=\$(cut -d" " -f1 /proc/uptime)
  c=\$(c""url -s -o /dev/null --max-time 1 -w %{http_code} $CURL_ARGS $URL)
  echo "\$t \$c" >> /tmp/probe
  sleep 0.05
done
PROBE
docker exec client sh -c "pkill -f '[p]robe-loop'; rm -f /tmp/probe; touch /tmp/probe" || true
docker exec -d client /tmp/probe-loop
sleep 3
blackhole() { docker exec pop-a-rtr sh -c "for c in INPUT FORWARD OUTPUT; do iptables -$1 \$c -j DROP; done"; }
blackhole I
trap 'blackhole D 2>/dev/null || true; docker exec client pkill -f '[p]robe-loop' || true' EXIT
# Wait (max 60 s) for 20 consecutive successes after the first failure.
for _ in $(seq 1 120); do
  sleep 0.5
  docker exec client awk '$2!="200"{f=1;n=0;next} f{n++} END{exit !(n>=20)}' /tmp/probe && break
done
blackhole D
docker exec client pkill -f '[p]robe-loop' || true
gap=$(docker exec client awk '$2!="200" && !f {f=$1} f && $2=="200" {print int(($1-f)*1000); exit}' /tmp/probe)
fails=$(docker exec client awk '$2!="200"' /tmp/probe | wc -l)
via=$(docker exec isp ip route show 10.100.0.1 | head -1)
echo "failover: bfd=$bfd gap_ms=${gap:-none} failed_probes=$fails"
echo "{\"measurement\":\"failover\",\"bfd\":$bfd,\"gap_ms\":${gap:-null},\"failed_probes\":$fails}" >> results.jsonl
[ -n "$gap" ]
