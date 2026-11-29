# Helpers for the measurement scripts (sourced; the caller runs from lab/).

# metric <node> <port> <prefix>: sum of the values of metric lines starting with prefix.
metric() {
  docker exec "$1" c""url -s "localhost:$2/metrics" | awk -v p="$3" 'index($0, p) == 1 {s += $NF} END {print s + 0}'
}

# wait_l7_up <l4 node> <l7 name>: wait until the L4 control plane routes to that L7.
wait_l7_up() {
  for _ in $(seq 1 40); do
    docker exec "$1" c""url -s localhost:9900/metrics | grep -q "edge_l4_backend_up{backend=\"$2\"} 1" && return 0
    sleep 1
  done
  echo "FAIL: $2 not up on $1" >&2; return 1
}

# load <out-file> <edgeload args...>: run edgeload in the client in the background.
load() {
  local out=$1; shift
  docker exec client edgeload "$@" > "$out" 2>&1 &
}

# json <file> <jq filter>: read the JSON line edgeload printed.
json() { tail -1 "$1" | jq -r "$2"; }

# record <file>: append edgeload's JSON line to results.jsonl.
record() { tail -1 "$1" >> results.jsonl; }

# wait_pop_a: wait until the isp routes the VIP through PoP A and the route
# has held for 5 s (an anycast route change moves open flows to the other PoP,
# whose L7s reset them).
wait_pop_a() {
  local held=0
  for _ in $(seq 1 60); do
    if docker exec isp ip route show 10.100.0.1 | grep -q 10.0.1.3; then held=$((held + 1)); else held=0; fi
    [ $held -ge 5 ] && return 0
    sleep 1
  done
  echo "FAIL: the isp does not route the VIP through PoP A" >&2; return 1
}
