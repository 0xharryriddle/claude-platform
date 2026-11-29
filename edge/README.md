# Edge Layer

*English · [Tiếng Việt](README.vi.md)*

The network path from a client to the Messages API, built at packet level in a
container lab: anycast over real BGP, an L4 load balancer written in XDP
(Maglev consistent hashing, a flow table, IP-in-IP, Direct Server Return) and
an L7 gateway in Go (TLS 1.3, P2C, health checks, outlier ejection, draining).
It is the first half of the Client & Edge Layer; the Client Web UI comes next.

Design: [spec](../docs/specs/2026-11-29-edge-layer-design.md) ·
[plan](../docs/plans/2026-11-29-edge-layer.md) ·
handbook chapter 8 ([EN](../docs/architecture-guide.html#c8)).

## The lab

Fifteen privileged containers on internal Docker networks inside Docker
Desktop's VM; the host needs no `sudo` and its network is untouched.

```
                     client (edgeload, curl)                net internet  10.0.0.0/24, MTU 1480
                              │
                        isp (BIRD, AS 64500)
               link-a ┌───────┴────────┐ link-b
         pop-a-rtr (AS 64501)      pop-b-rtr (AS 64502, prepends its AS twice)
             │ net pop-a                 │ net pop-b
   l4-a1 l4-a2 (XDP, BIRD)            l4-b1 (XDP, BIRD)
   l7-a1 l7-a2 l7-a3                  l7-b1 l7-b2
             └──────────── net backbone ─────────────┘
                     backend-1 backend-2 backend-3
```

| Piece | Where | What it does |
|---|---|---|
| Anycast | `lab/bird/` | Every L4 announces the VIP `10.100.0.1/32` while it has a healthy L7; PoP routers merge equal paths into ECMP (5-tuple hash); the isp prefers PoP A and falls back to PoP B |
| L4 data plane | `l4/bpf/xdp.c` | For TCP to `VIP:443`: flow table (LRU, 64 Ki) else Maglev table (65 537 slots), push an outer IPv4 header, `XDP_TX` to the L7's MAC |
| L4 control plane | `l4/`, `cmd/l4` | Health-checks each L7's `/healthz` (2 in a row), rebuilds the table over the healthy L7s, purges flows of dead ones (not of draining ones), toggles the BIRD announcement, metrics on `:9900` |
| Maglev | `maglev/` | Table construction from the paper (offset, skip, round-robin claiming) |
| L7 gateway | `l7/`, `cmd/l7` | TLS 1.3 on the VIP (decapsulated by `tunl0`, VIP on `lo`, replies straight to the client), h2c to backends, `request-id` and `traceparent`, P2C / random / round-robin / least, active health, outlier ejection, drain on SIGTERM |
| Backend | `backend/`, `cmd/backend` | Fake Messages API (JSON or SSE), latency, token pace and error rate settable at run time |
| Load | `load/`, `cmd/edgeload` | Counts OK, HTTP errors, streams broken before `message_stop`, connection errors; percentiles; which backend and L7 served |

## Path of a request

```
client ─SYN→ VIP:443 ─▶ isp ─▶ pop-a-rtr ─ECMP─▶ l4-a1
l4-a1 (XDP): flows[5-tuple]? ─miss→ maglev[hash % 65537] → l7-a2; push outer IPv4 ─XDP_TX─▶ l7-a2
l7-a2: tunl0 decapsulates → VIP on lo → TLS 1.3 → P2C → HTTP/2 (h2c) ─▶ backend-k
reply: l7-a2 ─▶ pop-a-rtr ─▶ isp ─▶ client          (never through L4: DSR)
```

Draining an L7: `/healthz` turns 503 → L4 stops giving it new flows (existing
flows stay through the flow table) → after 3 s the L7 closes its listener and
sends HTTP/2 GOAWAY → in-flight streams finish, or are cut at the window's end.

## Run it

Needs Docker Desktop (Linux VM with XDP, IP-in-IP and BTF), Go 1.25, `openssl`, `jq`.

```bash
lab/scripts/up.sh              # build the image, start the 15 nodes (--bfd for BFD)
lab/scripts/check-path.sh      # a streamed request and a 200 KB body through the whole edge
lab/scripts/test-lab.sh        # every measurement below with its threshold (~15 min)
lab/scripts/down.sh
```

Each measurement also runs alone: `failover.sh`, `l4-churn.sh`, `drain.sh`,
`dsr.sh`, `p2c.sh`, `outlier.sh`; results are appended to `lab/results.jsonl`.

`up.sh` adds one rule to Docker Desktop's VM:
`iptables -I DOCKER-USER -i edge-+ -o edge-+ -j ACCEPT`. The VM runs
`br_netfilter`, so Docker's isolation rules for internal networks drop bridged
packets whose destination is outside the network's subnet, which is every
routed packet of the lab. The rule only matches traffic between the lab's
bridges and lasts until the VM restarts.

## Tests

```bash
cd edge && GOTOOLCHAIN=local go test -race ./...   # unit tests (XDP tests skip)
lab/scripts/test-priv.sh ./...                     # all, including XDP via BPF_PROG_TEST_RUN, in a privileged container
edge/l4/generate.sh                                # regenerate the bpf2go bindings after editing xdp.c
```

## Results

RESULTS_PLACEHOLDER
