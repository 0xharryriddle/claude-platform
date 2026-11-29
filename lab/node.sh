#!/bin/sh
# Configures one lab node, then runs its command.
# Usage: /node.sh <role> [command...]   role: client|router|l4|l7|backend
# Env: GW = default gateway (optional).
set -eu
role=$1; shift

sysctl -qw net.ipv4.conf.all.rp_filter=0 net.ipv4.conf.default.rp_filter=0
for f in /proc/sys/net/ipv4/conf/*/rp_filter; do echo 0 > "$f"; done

case $role in
router)
  sysctl -qw net.ipv4.ip_forward=1 net.ipv4.fib_multipath_hash_policy=1
  ;;
l7)
  # IP-in-IP from L4 arrives on the fallback tunnel; the VIP lives on lo (DSR).
  ip link set tunl0 up
  echo 0 > /proc/sys/net/ipv4/conf/tunl0/rp_filter
  ip addr add 10.100.0.1/32 dev lo
  ;;
client|l4|backend) ;;
*) echo "unknown role $role" >&2; exit 2 ;;
esac

if [ -n "${GW:-}" ]; then ip route replace default via "$GW"; fi

if [ $# -eq 0 ]; then exec sleep infinity; fi
exec "$@"
