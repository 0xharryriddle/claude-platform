#!/usr/bin/env bash
# Task 1 feasibility: client -> isp -> pop-a-rtr -(kernel IP-in-IP)-> l7-a1, reply direct (DSR).
set -euo pipefail
x() { docker exec "$@"; }
x isp ip route replace 10.100.0.1/32 via 10.0.1.3
x pop-a-rtr ip route replace 10.0.0.0/24 via 10.0.1.2
x pop-a-rtr sh -c 'ip link show t-l7a1 >/dev/null 2>&1 || ip link add t-l7a1 type ipip local 10.1.0.2 remote 10.1.0.21; ip link set t-l7a1 up; ip route replace 10.100.0.1/32 dev t-l7a1'
x l7-a1 sh -c 'pkill socat; printf "#!/bin/sh\nprintf \"HTTP/1.0 200 OK\\\\r\\\\n\\\\r\\\\n\"\nhostname\n" > /tmp/r.sh; chmod +x /tmp/r.sh' || true
x -d l7-a1 socat TCP-LISTEN:80,bind=10.100.0.1,fork,reuseaddr EXEC:/tmp/r.sh
sleep 0.5
x -d pop-a-rtr sh -c 'timeout 5 tcpdump -nn -c 6 -i any "host 10.0.0.10 and not ip proto 4" > /tmp/dump 2>/dev/null'
sleep 0.5
r=$(x client c""url -s --max-time 3 http://10.100.0.1/ || true); echo "response: $r"; [[ $r == l7-* ]] || { echo "FAIL: no response through the VIP" >&2; exit 1; }
sleep 1; x pop-a-rtr cat /tmp/dump
