#!/bin/sh
# Configures one lab node, then runs its command.
# Usage: /node.sh <role> [command...]   role: client|router|l4|l7|backend
# Env: GW = default gateway; BFD=1 enables BFD on routers; L7S, HASH, LRU for l4.
set -eu
role=$1; shift

sysctl -qw net.ipv4.conf.all.rp_filter=0 net.ipv4.conf.default.rp_filter=0
for f in /proc/sys/net/ipv4/conf/*/rp_filter; do echo 0 > "$f"; done
if [ -n "${GW:-}" ]; then ip route replace default via "$GW"; fi

# render <template> <out>: fills the BFD markers.
render() {
  if [ "${BFD:-0}" = 1 ]; then
    sed -e 's|#BFD#|bfd on;|' \
        -e 's|#BFDPROTO#|protocol bfd { interface "*" { min rx interval 300 ms; min tx interval 300 ms; multiplier 3; }; }|' "$1" > "$2"
  else
    cp "$1" "$2"
  fi
}

case $role in
router)
  sysctl -qw net.ipv4.ip_forward=1 net.ipv4.fib_multipath_hash_policy=1
  mkdir -p /run/bird
  render "/etc/bird-lab/$(hostname).conf" /etc/bird.conf
  [ $# -gt 0 ] || set -- bird -f -c /etc/bird.conf
  ;;
l4)
  own=$(ip -o -4 addr show | awk '$4 ~ /^10\.[12]\.0\./ {sub("/.*", "", $4); print $4}')
  case $own in
  10.1.*) as=64601 peer=10.1.0.2 peer_as=64501 ;;
  *)      as=64602 peer=10.2.0.2 peer_as=64502 ;;
  esac
  mkdir -p /run/bird
  sed -e "s/@OWN@/$own/g" -e "s/@AS@/$as/" -e "s/@PEER@/$peer/" -e "s/@PEER_AS@/$peer_as/" \
    /etc/bird-lab/l4.conf.tmpl > /etc/bird.conf
  bird -c /etc/bird.conf
  [ $# -gt 0 ] || set -- l4 --own-ip "$own" --l7 "$L7S" --hash "${HASH:-maglev}" --lru="${LRU:-true}"
  ;;
l7)
  # IP-in-IP from L4 arrives on the fallback tunnel; the VIP lives on lo (DSR).
  ip link set tunl0 up
  echo 0 > /proc/sys/net/ipv4/conf/tunl0/rp_filter
  ip addr add 10.100.0.1/32 dev lo
  if [ $# -eq 0 ]; then
    # Stand-in until the L7 gateway exists: hostname on VIP:443, 200 on :9901.
    printf '#!/bin/sh\nprintf "HTTP/1.0 200 OK\\r\\n\\r\\n"\nhostname\n' > /tmp/r.sh
    chmod +x /tmp/r.sh
    socat TCP-LISTEN:9901,fork,reuseaddr EXEC:/tmp/r.sh &
    set -- socat TCP-LISTEN:443,bind=10.100.0.1,fork,reuseaddr EXEC:/tmp/r.sh
  fi
  ;;
client|backend) ;;
*) echo "unknown role $role" >&2; exit 2 ;;
esac

if [ $# -eq 0 ]; then exec sleep infinity; fi
exec "$@"
