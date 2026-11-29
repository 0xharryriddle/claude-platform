# Edge Layer Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build the edge of the platform in a container lab: anycast over BGP, an XDP L4 load balancer (Maglev, LRU flow table, IP-in-IP, DSR) and a Go L7 gateway (TLS 1.3, P2C, health, outlier ejection, drain), each mechanism proven by a test and a measurement.

**Architecture:** 15 privileged containers on internal Docker networks inside Docker Desktop's VM. BIRD routes the VIP; a C XDP program loaded by a Go control plane forwards to L7 nodes; L7 proxies to fake Messages API backends over h2c. One Go module `edge/`, one image, lab files under `lab/`.

**Tech Stack:** Go 1.25 (`GOTOOLCHAIN=local`), C for XDP (clang, libbpf headers, inside the image build), `github.com/cilium/ebpf` (bpf2go), BIRD 3, Alpine, Docker Compose.

**Spec:** `docs/specs/2026-11-29-edge-layer-design.md`

## Global Constraints

- VIP `10.100.0.1/32`, port 443. Networks: internet `10.0.0.0/24` (MTU 1480), link-a `10.0.1.0/24`, link-b `10.0.2.0/24`, pop-a `10.1.0.0/24`, pop-b `10.2.0.0/24`, backbone `10.9.0.0/24`.
- Host suffixes: routers `.2` (isp is `.2` on internet, link-a and link-b; PoP routers are `.3` on their link and `.2` on their PoP), L4 `.11`/`.12`, L7 `.21`–`.23`, backends `.31`–`.33`, client `10.0.0.10`.
- AS numbers: isp 64500, pop-a-rtr 64501, pop-b-rtr 64502, PoP A L4s 64601, PoP B L4 64602. Hold 9 s, keepalive 3 s; BFD 300 ms × 3 when `BFD=1`.
- Maglev `m = 65537`. Flow table 65 536 entries. At most 64 L7 backends per L4.
- Health: interval 1 s, timeout 500 ms, 2 failures down, 2 successes up (L4 → L7 and L7 → backend).
- Outlier: 5 consecutive failures; ejection 30 s × 2^(n−1), cap 5 min; at most 50 % ejected.
- L7 timeouts: connect 2 s, response header 30 s, request 10 min. Drain delay 3 s, drain window 60 min (lab 20 s).
- Ports: L7 admin 9901, L4 metrics 9900, backend 8000.
- Errors use the Anthropic envelope `{"type":"error","error":{"type":…,"message":…}}`.
- Privileged tests are gated by `EDGE_DOCKER_TESTS=1` and run in a container; the host never needs `sudo`.
- No CI, no repo-hygiene additions. Build with `-p 2` (low RAM).
- Commits: conventional commits; body names "Edge Layer — Task N: …" in full words; no attribution trailer.
- Docs English-first with `.vi.md` companions.

## Decisions this plan makes against the spec's wording

- `x/net` is not added: Go 1.25's `net/http` serves and dials unencrypted HTTP/2 (`http.Protocols.SetUnencryptedHTTP2`), and `Server.Shutdown` sends GOAWAY.
- `modulo` hashing is done by the control plane, not the XDP program: it fills the 65 537-slot table with `healthy[i % n]`, which remaps keys like `hash % n` when `n` changes. The XDP `config` map therefore holds only `own_ip`, `own_mac`, `lru_enabled`.
- An empty table slot holds `NoBackend = 0xFFFFFFFF`; XDP drops on it.

## Review Focus

1. A request body larger than one packet after encapsulation (MSS against MTU 1480/1500) must succeed → Task 9 smoke posts a 200 KB body through the VIP.
2. A client that cancels a stream must cancel the upstream request and release the backend's in-flight count, or P2C's load leaks → Task 7 test `TestClientCancelReleasesInflight`.
3. A health result alternating ok/fail must not flap the state or rewrite the Maglev table every second → Task 4 test `TestTrackerDoesNotFlap`.
4. Picking with zero or one available backend (all ejected, all down) must return `ErrNoBackend` or the single backend, never panic → Task 7 test `TestPoliciesWithZeroAndOneBackend`.
5. L4 starting before any L7 is up must not announce the VIP, then announce once two checks succeed → Task 4 test `TestAnnounceFollowsHealthyCount`.

---

### Task 1: Lab skeleton and feasibility

Prove the lab's network can carry IP-in-IP with DSR and that `XDP_TX` works on a veth, before writing real code.

**Files:**
- Create: `edge/go.mod` (module `github.com/0xharryriddle/claude-platform/edge`, `go 1.25.0`)
- Create: `edge/Dockerfile`, `lab/docker-compose.yml`, `lab/node.sh`, `lab/scripts/up.sh`, `lab/scripts/down.sh`, `lab/scripts/check-path.sh`
- Create (deleted at the end of the task): `lab/spike/reflect.c`

**Interfaces:**
- Produces: image `edge-lab` with `/usr/local/bin/{l4,l7,backend,edgeload}` (absent until their tasks), `bird`, `birdc`, `iproute2`, `curl`, `socat`, `tcpdump`, `bpftool`, `ethtool`. `lab/node.sh <role>` configures addresses, sysctls and routes for a node, then `exec`s the role's command (`$CMD`). `up.sh [--bfd]` builds and starts the lab; `down.sh` removes it.

- [ ] **Step 1: Dockerfile.** Stage `build` from `golang:1.25-alpine` with `clang llvm libbpf-dev linux-headers`, `ENV GOTOOLCHAIN=local CGO_ENABLED=0`, builds every `./cmd/...` that exists with `go build -p 2 -trimpath -o /out/ ./cmd/...`. Runtime from `alpine:3.22` with the packages above, the binaries and `lab/node.sh` (build context is the repo root so `edge/` and `lab/` are both visible).
- [ ] **Step 2: Compose.** Six networks, all `internal: true`, with the subnets from Global Constraints; `internet` has `driver_opts: {com.docker.network.driver.mtu: "1480"}`. 15 services (client, isp, pop-a-rtr, pop-b-rtr, l4-a1, l4-a2, l4-b1, l7-a1..a3, l7-b1..b2, backend-1..3), each `privileged: true`, image `edge-lab`, static `ipv4_address`, `command: ["/node.sh", "<role>"]`. L7s join their PoP network and backbone; backends join backbone only.
- [ ] **Step 3: `node.sh`.** Finds each interface by the address it holds (interface order is not stable). Roles:
  - routers: `ip_forward=1`, `rp_filter=0`, `fib_multipath_hash_policy=1`; in this task, static routes (VIP and client net) instead of BIRD;
  - client: default via `10.0.0.2`;
  - L7: `ip link set tunl0 up`, `rp_filter=0` on `all` and `tunl0`, `ip addr add 10.100.0.1/32 dev lo`, default via its PoP router `.2`;
  - L4 and backends: default via PoP router or none.
- [ ] **Step 4: Static DSR path.** In this task only, `pop-a-rtr` creates `ipip` tunnel `t-l7a1` to `10.1.0.21` and routes the VIP into it; `l7-a1` runs `socat TCP-LISTEN:80,bind=10.100.0.1,fork,reuseaddr SYSTEM:'printf "HTTP/1.0 200 OK\r\n\r\n"; hostname'`. `check-path.sh` runs `curl -s http://10.100.0.1/` in `client` and runs `tcpdump -c` on `pop-a-rtr`'s link-a interface to show the reply took the direct route.
  Run: `lab/scripts/up.sh && lab/scripts/check-path.sh`
  Expected: prints `l7-a1`; the reply leaves `l7-a1` with source `10.100.0.1` toward `pop-a-rtr`, with no IP-in-IP header.
- [ ] **Step 5: XDP_TX spike.** `lab/spike/reflect.c` answers ICMP echo for `l4-a1`'s address in XDP (swap MACs and IPs, type 0, fix checksum, `XDP_TX`). Compile with clang inside the build stage; attach with `ip link set dev <if> xdp obj reflect.o sec xdp` (native), then `xdpgeneric`.
  Run: set `net.ipv4.icmp_echo_ignore_all=1` on `l4-a1` (so only XDP can answer), then `docker exec pop-a-rtr ping -c3 10.1.0.11` with each mode.
  Expected: replies in at least one mode. Record which mode works as `Task 1: Ruling: XDP mode <native|generic>` in the ledger; Task 4's `--xdp-mode` default follows it. If neither works, stop and ask.
- [ ] **Step 6: Clean up and commit.** Delete `lab/spike/` and the static tunnel lines (BIRD replaces them in Task 5; `check-path.sh` keeps the curl check against the VIP for later tasks).

```bash
git add edge/go.mod edge/Dockerfile lab/
git commit -m "feat(edge): add lab topology and image" -m "Edge Layer — Task 1: lab skeleton and feasibility. ..."
```

### Task 2: Maglev table

**Files:**
- Create: `edge/maglev/maglev.go`, `edge/maglev/maglev_test.go`

**Interfaces:**
- Produces: `const DefaultM = 65537`; `func Build(backends []string, m int) ([]int, error)` returns a table of length `m` whose entries index `backends`; error for non-prime `m`, for `len(backends) == 0`, or `len(backends) > m`. `func Modulo(n, m int) []int` returns `t[i] = i % n` (the contrast table).

- [ ] **Step 1: Write the failing tests.**
  - `TestBuildBalance`: for N in {3, 5, 16, 64}, every backend's slot count is within 1 % of `m/N`.
  - `TestBuildMinimalDisruption`: N = 10, remove backend 4: every slot not owned by backend 4 keeps its owner (compare by name); report the moved fraction with `t.Logf`.
  - `TestModuloDisruption`: same removal with `Modulo`; moved fraction ≥ 0.8 (contrast logged next to Maglev's).
  - `TestBuildDeterministic`: two calls with the same input give equal tables.
  - `TestBuildRejects`: `m = 65536`, empty backends, 4 backends with `m = 3` all return errors.
- [ ] **Step 2: Run** `cd edge && GOTOOLCHAIN=local go test ./maglev/` → FAIL (undefined: Build).
- [ ] **Step 3: Implement** `Build` as spec §5.3 / handbook §8.2: `offset = h1(name) % m`, `skip = h2(name) % (m-1) + 1`, backends take turns claiming their next free slot until all `m` are filled. `h1` and `h2` are FNV-1a 64 over the name with two different seeds (`"\x00"` and `"\x01"` prefixes).
- [ ] **Step 4: Run** the same command → PASS.
- [ ] **Step 5: Commit** `feat(edge): add Maglev table construction` (Task 2).

### Task 3: XDP program and loader

**Files:**
- Create: `edge/l4/xdp.c`, `edge/l4/gen.go`, `edge/l4/generate.sh`, `edge/l4/dataplane.go`, `edge/l4/dataplane_test.go`, `lab/scripts/test-priv.sh`
- Generated and committed: `edge/l4/xdp_bpfel.go`, `edge/l4/xdp_bpfel.o`

**Interfaces:**
- Produces (package `l4`):
  - `const NoBackend uint32 = 0xFFFFFFFF`, `const TableSize = 65537`, `const MaxBackends = 64`
  - `type Backend struct{ IP netip.Addr; MAC net.HardwareAddr }`
  - `type Config struct{ OwnIP netip.Addr; OwnMAC net.HardwareAddr; LRU bool }`
  - `type Counter struct{ Packets, Bytes uint64 }`; `type Stats struct{ Backends [MaxBackends]Counter; Hits, Misses, Passes, Drops uint64 }`
  - `func Load() (*Dataplane, error)`; methods `Attach(iface string, generic bool) error`, `SetConfig(Config) error`, `SetBackend(idx uint32, b Backend) error`, `SetTable(t []uint32) error` (length `TableSize`), `PurgeFlows(idx uint32) (int, error)`, `Stats() (Stats, error)`, `Run(frame []byte) (action uint32, out []byte, err error)` (wraps `BPF_PROG_TEST_RUN`), `Close() error`.
  - `lab/scripts/test-priv.sh [pkgs]`: runs `go test` with `EDGE_DOCKER_TESTS=1` inside a privileged `golang:1.25-alpine` container with the repo mounted and a named volume for the module cache.

- [ ] **Step 1: Generate bindings.** `gen.go`: `//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -cc clang -cflags "-O2 -g -Wall" -target bpfel xdp xdp.c`. `generate.sh` runs `go generate ./l4/` inside the build stage image (clang and libbpf headers live there) and leaves the outputs in the tree. Add `github.com/cilium/ebpf` at its latest release that builds with Go 1.25.
- [ ] **Step 2: Write the failing tests** (each skips unless `EDGE_DOCKER_TESTS=1`; frames built with a small helper `tcpFrame(src, dst netip.AddrPort, flags)` in the test file):
  - `TestEncapsulatesVIPTraffic`: backend 0 = `10.1.0.21`/`02:00:00:00:00:21`, table all 0, config own `10.1.0.11`/`02:..:11`. A SYN to `10.100.0.1:443` → `XDP_TX`; output = 14-byte Ethernet (dst backend MAC, src own MAC) + outer IPv4 (proto 4, src own IP, dst backend IP, TTL 64, valid checksum, total length = inner + 20) + the unchanged inner packet.
  - `TestPassesOtherTraffic`: port 80 to the VIP, TCP to another address, UDP to the VIP, an IPv4 fragment (MF set) → `XDP_PASS` each; `Stats().Passes == 4`.
  - `TestFlowHitSurvivesTableChange`: send a SYN (table → backend 0), switch table to all 1, send the next packet of the same 5-tuple → still backend 0; `Hits == 1, Misses == 1`.
  - `TestLRUOffRehashes`: same as above with `LRU: false` → second packet goes to backend 1.
  - `TestNoBackendDrops`: table all `NoBackend` → `XDP_DROP`, `Drops == 1`.
  - `TestPurgeFlows`: two flows on backend 0, one on backend 1; `PurgeFlows(0)` returns 2; the backend-1 flow still hits.
  - `TestStatsCountBytes`: 3 packets to backend 0 → `Backends[0].Packets == 3`, `Bytes` = sum of inner frame lengths.
- [ ] **Step 3: Run** `lab/scripts/test-priv.sh ./l4/` → FAIL (undefined: Load).
- [ ] **Step 4: Implement `xdp.c` and `dataplane.go`** as spec §5.1 with the decisions above. Flow key: `struct { __be32 saddr, daddr; __be16 sport, dport; __u8 proto; __u8 pad[3]; }`; hash `jhash` over the key, slot `hash % TableSize`. Use `bpf_xdp_adjust_head(ctx, -20)`, re-check bounds after it, compute the outer checksum with a 10-word fold. Insert into `flows` on every miss when `lru_enabled`. `SetTable` uses `BatchUpdate`.
- [ ] **Step 5: Run** `lab/scripts/test-priv.sh ./l4/` → PASS.
- [ ] **Step 6: Commit** `feat(edge): add XDP L4 data plane` (Task 3).

### Task 4: Health tracking and L4 control plane

**Files:**
- Create: `edge/health/tracker.go`, `edge/health/tracker_test.go`
- Create: `edge/l4/control.go`, `edge/l4/control_test.go`, `edge/l4/neigh.go`, `edge/l4/neigh_test.go`, `edge/cmd/l4/main.go`

**Interfaces:**
- Consumes: `maglev.Build`, `maglev.Modulo`, `maglev.DefaultM`; `l4.Dataplane` methods.
- Produces:
  - package `health`: `type Tracker struct{ Fall, Rise int }` (zero values mean 2 and 2) with `Observe(ok bool) (up, changed bool)`; starts down.
  - package `l4`: `type Node struct{ Name string; IP netip.Addr; AdminPort int }`; `type Result int` with `Up`, `Draining`, `Dead`; `type Maps interface{ SetBackend(uint32, Backend) error; SetTable([]uint32) error; PurgeFlows(uint32) (int, error) }` (`*Dataplane` satisfies it; tests use a fake); `type Controller struct{ Maps Maps; Nodes []Node; Check func(context.Context, Node) Result; Resolve func(netip.Addr) (net.HardwareAddr, error); Hash string /* "maglev"|"modulo" */; Announce func(up bool) error }` with `Tick(ctx) error`, `Run(ctx, interval time.Duration)`, `Metrics(w io.Writer)`.
  - `func CheckHTTP(timeout time.Duration) func(context.Context, Node) Result`: 200 → `Up`, 503 → `Draining`, other status → `Draining`, connection error or timeout → `Dead`.
  - `func ResolveMAC(ip netip.Addr) (net.HardwareAddr, error)`: reads `/proc/net/arp`; when missing, sends one UDP datagram to `ip:9` to trigger ARP and retries for up to 1 s. Parsing is a separate `parseARP(r io.Reader, ip netip.Addr)` for tests.
  - `cmd/l4` flags: `--own-ip`, `--vip 10.100.0.1`, `--l7 name=ip,...`, `--admin-port 9901`, `--hash maglev`, `--lru=true`, `--xdp-mode <Task 1 ruling>`, `--metrics :9900`, `--bird-protocol vip`, `--interval 1s`. Interface = the one holding `--own-ip`. `Announce` runs `birdc enable|disable <protocol>` only when the value changes.
- [ ] **Step 1: Write the failing tests.**
  - `TestTrackerThresholds`: down; ok → down; ok → up (changed); fail → up; fail → down (changed).
  - `TestTrackerDoesNotFlap` (Review Focus 3): from up, alternating fail/ok ×10 → stays up, `changed` never true.
  - `TestControllerBuildsTableFromHealthyNodes`: 3 nodes, all `Up` for 2 ticks → table built by `maglev.Build` over the sorted healthy names, entries mapped to each node's stable index (its position in `Nodes`); backends written before the table.
  - `TestDrainingKeepsFlows`: a node goes `Draining` for 2 ticks → leaves the table, `PurgeFlows` not called.
  - `TestDeadPurgesFlows`: a node goes `Dead` for 2 ticks → leaves the table, `PurgeFlows(idx)` called once.
  - `TestModuloHash`: `Hash: "modulo"` → table equals `Modulo` over healthy nodes mapped to stable indices.
  - `TestNoHealthyNodeFillsNoBackend`: all down → table of `NoBackend`.
  - `TestAnnounceFollowsHealthyCount` (Review Focus 5): first tick with all `Dead` → `Announce(false)`; after 2 `Up` ticks → `Announce(true)` exactly once.
  - `TestTableWrittenOnlyOnChange`: 5 steady ticks → `SetTable` called once.
  - `TestParseARP`: a sample `/proc/net/arp` with a complete entry, an incomplete one (flags `0x0`) and another IP → only the complete one's MAC is returned.
  - `TestCheckHTTP`: `httptest` servers answering 200, 503, 500, and a closed port → `Up`, `Draining`, `Draining`, `Dead`.
- [ ] **Step 2: Run** `cd edge && GOTOOLCHAIN=local go test ./health/ ./l4/` → FAIL (undefined symbols; Dataplane tests skip).
- [ ] **Step 3: Implement** the tracker, controller, `CheckHTTP`, `ResolveMAC` and `cmd/l4`. Metrics lines: `edge_l4_backend_up{backend="…"} 0|1`, `edge_l4_table_version N`, `edge_l4_backend_packets_total{backend="…"}`, `edge_l4_backend_bytes_total{backend="…"}`, `edge_l4_flow_hits_total`, `edge_l4_flow_misses_total`, `edge_l4_drops_total`.
- [ ] **Step 4: Run** the same command → PASS; `lab/scripts/test-priv.sh ./l4/` → PASS.
- [ ] **Step 5: Commit** `feat(edge): add L4 control plane with health-driven Maglev updates` (Task 4).

### Task 5: BGP and anycast

**Files:**
- Create: `lab/bird/isp.conf`, `lab/bird/pop-a-rtr.conf`, `lab/bird/pop-b-rtr.conf`, `lab/bird/l4.conf.tmpl`, `lab/scripts/failover.sh`
- Modify: `lab/node.sh` (routers and L4 start `bird`; L4 then runs `l4`), `lab/docker-compose.yml`, `lab/scripts/up.sh` (`--bfd` renders `#BFD#` markers)

**Interfaces:**
- Consumes: `cmd/l4` and its `--bird-protocol vip`.
- Produces: the VIP reachable from `client` through BGP; `failover.sh [--bfd]` prints `gap_ms` and appends a JSON line to `lab/results.jsonl`.

- [ ] **Step 1: BIRD configs.** Every BGP protocol has explicit `import`/`export` filters (BIRD 3 refuses eBGP without them), `hold time 9; keepalive time 3;`.
  - L4 (template rendered by `node.sh` with router id and AS): `protocol static vip { ipv4; route 10.100.0.1/32 blackhole; }`, starts disabled; one BGP session to its PoP router exporting only `proto = "vip"`, importing none.
  - PoP routers: sessions to their L4s (import the VIP), session to isp (export the VIP and nothing else, import the client net); `protocol kernel { ipv4 { export all; }; merge paths on; }`. pop-b-rtr exports to isp with `bgp_path.prepend(64502); bgp_path.prepend(64502);`.
  - isp: sessions to both PoP routers; static `10.0.0.0/24` exported to them; kernel protocol exports all.
  - `#BFD#` lines become `bfd on;` in the isp↔PoP sessions and add `protocol bfd { interface "*" { min rx interval 300 ms; min tx interval 300 ms; multiplier 3; }; }`.
- [ ] **Step 2: Smoke.** Until Task 7, L7s run the Task 1 `socat` responder on port 443 (plain HTTP, so curl uses `http://10.100.0.1:443/`); `l4 --admin-port` health checks need `/healthz`, so in this task run `l4` with `--l7` pointing at a `socat` that answers `HTTP/1.0 200` on `:9901`.
  Run: `lab/scripts/up.sh && lab/scripts/check-path.sh`
  Expected: `birdc show route 10.100.0.1/32` on `pop-a-rtr` lists two next hops (`l4-a1`, `l4-a2`); on `isp`, best path via `10.0.1.3`; the client's curl to the VIP returns one of `l7-a1..a3`.
- [ ] **Step 3: `failover.sh`.** Probes with a loop of `curl --max-time 1 $URL` at 20/s from `client` (timestamps in ms; `URL` defaults to `http://10.100.0.1:443/`, Task 7 switches the default to the HTTPS `/v1/models` URL with `--cacert`), runs `docker pause pop-a-rtr`, waits for 20 consecutive successes, unpauses. `gap_ms` = last failure − first failure.
  Run: `lab/scripts/failover.sh` then `lab/scripts/up.sh --bfd && lab/scripts/failover.sh --bfd`
  Expected: without BFD `gap_ms` ≤ 10 000; with BFD ≤ 1 500.
- [ ] **Step 4: Commit** `feat(edge): announce the VIP over BGP with ECMP and BFD` (Task 5).

### Task 6: Fake backend and load generator

**Files:**
- Create: `edge/backend/server.go`, `edge/backend/server_test.go`, `edge/cmd/backend/main.go`
- Create: `edge/load/load.go`, `edge/load/load_test.go`, `edge/cmd/edgeload/main.go`

**Interfaces:**
- Produces:
  - `backend.Server{ Name string }` with `SetBehaviour(latency, tokenDelay time.Duration, errorRate float64)` and `ServeHTTP`. Routes: `POST /v1/messages`, `GET /v1/models`, `GET /healthz`, `POST /_admin` (JSON `{latency_ms, token_delay_ms, error_rate}`). Every response sets `x-backend`.
  - `cmd/backend` flags: `--name`, `--listen :8000`, `--latency 0`, `--token-delay 20ms`, `--error-rate 0`; server accepts HTTP/1.1 and h2c.
  - `load.Options{ URL string; CAFile string; Concurrency int; Requests int; Duration time.Duration; Stream bool; MaxTokens int; BodyBytes int }`; `load.Run(ctx, Options) Result`; `Result{ OK, HTTPErrors, Broken, ConnErrors int; TTFB, Total Percentiles; Backends map[string]int }`; `Percentiles{ P50, P99, Max time.Duration }`; `func (r Result) JSON(label string) []byte`.
  - `cmd/edgeload` flags mirror `Options` plus `--label` and `--out lab/results.jsonl`; prints a summary and appends the JSON line.
- [ ] **Step 1: Write the failing tests.**
  - `TestStreamFormat`: `max_tokens: 3`, `stream: true` → events in order `message_start, content_block_start, content_block_delta ×3, content_block_stop, message_delta, message_stop`, each with matching `event:` and JSON `data:` (`type` field equals the event name).
  - `TestNonStreaming`: JSON body with `type: "message"`, `content[0].type == "text"`, `usage.output_tokens == max_tokens`.
  - `TestErrorRate`: `errorRate = 1` → 500 with the error envelope; `0` → 200.
  - `TestAdminChangesBehaviour`: `POST /_admin {"latency_ms": 50}` → next request's first byte ≥ 50 ms later.
  - `TestServesH2C`: client with `Protocols` set to unencrypted HTTP/2 only → `resp.ProtoMajor == 2`.
  - `TestLoadCountsBrokenStreams`: a server that closes after 2 deltas → `Broken == 1`; a full stream → `OK == 1`; a 500 → `HTTPErrors == 1`; a closed port → `ConnErrors == 1`.
  - `TestLoadRecordsBackends`: `x-backend: b1` on 3 requests → `Backends["b1"] == 3`.
- [ ] **Step 2: Run** `cd edge && GOTOOLCHAIN=local go test ./backend/ ./load/` → FAIL.
- [ ] **Step 3: Implement.** A stream is OK only if `message_stop` was read; `BodyBytes` pads the user message to that size.
- [ ] **Step 4: Run** → PASS.
- [ ] **Step 5: Commit** `feat(edge): add fake Messages API backend and load generator` (Task 6).

### Task 7: L7 gateway

**Files:**
- Create: `edge/l7/balancer.go`, `edge/l7/balancer_test.go`, `edge/l7/pool.go`, `edge/l7/gateway.go`, `edge/l7/gateway_test.go`, `edge/l7/headers.go`, `edge/l7/headers_test.go`, `edge/l7/errors.go`, `edge/cmd/l7/main.go`, `lab/scripts/gen-ca.sh`
- Modify: `lab/docker-compose.yml`, `lab/node.sh` (L7 runs `l7`, backends run `backend`, L4 health checks the real `/healthz`)

**Interfaces:**
- Consumes: `backend.Server` and `load.Run` in tests.
- Produces:
  - `type Backend struct{ Name string; URL *url.URL }` with unexported `inflight atomic.Int64`, `healthy`, `ejected` state; `Inflight() int64`.
  - `type Policy interface{ Pick(available []*Backend) *Backend }`; `func NewPolicy(name string, r *rand.Rand) (Policy, error)` for `p2c`, `random`, `round-robin`, `least`; `Pick` returns nil on an empty slice.
  - `type Pool struct{ Backends []*Backend; Policy Policy; Outlier *Outlier /* nil until Task 8 */ }` with `Available() []*Backend` and `Acquire() (b *Backend, release func(ok bool), err error)`; `var ErrNoBackend`.
  - `type Gateway struct{ Pool *Pool; Transport http.RoundTripper }` implementing `http.Handler`, with `Inflight() int64` and `BytesSent() int64`; `func NewTransport() *http.Transport` (h2c only, dial timeout 2 s, `ResponseHeaderTimeout` 30 s).
  - `func writeError(w http.ResponseWriter, status int, typ, msg string)`; `func injectHeaders(h http.Header)`.
  - `cmd/l7` flags: `--listen 10.100.0.1:443`, `--admin :9901`, `--cert`, `--key`, `--backends name=url,...`, `--policy p2c`, `--drain-delay 3s`, `--drain-window 60m`. TLS: `MinVersion: tls.VersionTLS13`, `NextProtos: ["h2", "http/1.1"]`. Admin serves `/healthz` (200) and `/metrics` (`edge_l7_inflight`, `edge_l7_response_bytes_total`, `edge_l7_backend_inflight{backend}`).
  - `gen-ca.sh`: dev CA and a certificate for `edge.local` with SAN `IP:10.100.0.1`, written to `lab/certs/` (git-ignored).
- [ ] **Step 1: Write the failing tests.**
  - `TestP2CPicksLessLoaded`: two backends with inflight 5 and 1, a `rand` that samples both → picks the one with 1; over 1 000 picks from {0, 0, 10} inflight, the loaded one is picked < 15 % of the time.
  - `TestPoliciesWithZeroAndOneBackend` (Review Focus 4): every policy returns nil for an empty slice and the only backend for one.
  - `TestRoundRobinCycles`, `TestLeastPicksMinimum`.
  - `TestAcquireReleaseCountsInflight`: `Acquire` increments, `release(true)` decrements; no available backend → `ErrNoBackend`.
  - `TestGatewayProxiesStream`: gateway in front of a `backend.Server` over h2c → client reads a full SSE stream; response has `x-backend`; backend saw `request-id` and a `traceparent`.
  - `TestGatewayRoutes`: `GET /nope` → 404 envelope `not_found_error`; no backend → 503 `overloaded_error` with `retry-after: 1`; backend port closed → 502 `api_error`; backend slower than a test-shortened header timeout → 504 `api_error`.
  - `TestClientCancelReleasesInflight` (Review Focus 2): client cancels mid-stream → backend's request context is done within 1 s and `Gateway.Inflight()` and the backend's `Inflight()` return to 0.
  - `TestInjectHeaders`: absent `request-id` → `req_` + 24 hex; present → kept. Absent `traceparent` → valid `00-<32 hex>-<16 hex>-01`; present → same trace id, different span id. Hop-by-hop headers stripped.
- [ ] **Step 2: Run** `cd edge && GOTOOLCHAIN=local go test ./l7/` → FAIL.
- [ ] **Step 3: Implement** with `httputil.ReverseProxy` (`FlushInterval: -1`, `Rewrite` sets the chosen backend from the request context and calls `injectHeaders`, `ErrorHandler` maps dial errors to 502 and timeouts to 504, `ModifyResponse` reports 5xx as a failure). Each request gets `context.WithTimeout(10 min)`. `BytesSent` counts bytes through a `ResponseWriter` wrapper that keeps `Flush`.
- [ ] **Step 4: Run** → PASS.
- [ ] **Step 5: Lab smoke.** `lab/scripts/up.sh` (now generates certs, runs real L7s and backends); `check-path.sh` becomes `curl --cacert lab/certs/ca.pem https://10.100.0.1/v1/messages` with a streamed request.
  Expected: a full SSE stream ending in `message_stop`, `x-backend` set, HTTP/2.
- [ ] **Step 6: Commit** `feat(edge): add L7 gateway with TLS 1.3 and P2C` (Task 7).

### Task 8: Active health and outlier ejection

**Files:**
- Create: `edge/l7/outlier.go`, `edge/l7/outlier_test.go`, `edge/l7/health.go`, `edge/l7/health_test.go`, `lab/scripts/outlier.sh`
- Modify: `edge/l7/pool.go`, `edge/cmd/l7/main.go`

**Interfaces:**
- Consumes: `health.Tracker`; `Pool`, `Backend`.
- Produces: `type Outlier struct{ Consecutive int; Base, Max time.Duration; MaxPercent int; Now func() time.Time }` (zero values mean 5, 30 s, 5 min, 50, `time.Now`) with `Report(b *Backend, ok bool, total int)` and `Ejected(b *Backend) bool`; `func RunHealth(ctx context.Context, p *Pool, client *http.Client, interval time.Duration)`; `Pool.Available()` now excludes unhealthy and ejected backends; backends start healthy until their first two failed checks. `outlier.sh` prints the ejection time and the client-visible error rate.
- [ ] **Step 1: Write the failing tests.**
  - `TestEjectAfterConsecutiveFailures`: 4 failures → not ejected; 5th → ejected; a success in between resets the count.
  - `TestEjectionBackoff`: ejection 1 lasts 30 s, 2 lasts 60 s, … capped at 5 min (fake clock).
  - `TestEjectionReturns`: after the duration passes, `Ejected` is false.
  - `TestMaxEjectionPercent`: 3 backends; first reaches 5 failures → ejected; second reaches 5 → not ejected (1 of 3 is the 50 % cap).
  - `TestHealthMarksDownAndUp`: a backend whose `/healthz` fails twice leaves `Available()`, returns after two successes.
- [ ] **Step 2: Run** `cd edge && GOTOOLCHAIN=local go test ./l7/` → FAIL.
- [ ] **Step 3: Implement**; `Acquire`'s `release(ok)` calls `Outlier.Report`.
- [ ] **Step 4: Run** → PASS.
- [ ] **Step 5: `outlier.sh`.** `POST /_admin {"error_rate": 1}` on `backend-2`, run `edgeload --requests 300 --concurrency 10`, then restore.
  Expected: errors ≤ 5 per L7 node before `backend-2` is ejected; overall error rate < 5 %.
- [ ] **Step 6: Commit** `feat(edge): add active health checks and outlier ejection to L7` (Task 8).

### Task 9: Drain, L4 churn and DSR measurements

**Files:**
- Create: `edge/l7/drain.go`, `edge/l7/drain_test.go`, `lab/scripts/drain.sh`, `lab/scripts/l4-churn.sh`, `lab/scripts/dsr.sh`
- Modify: `edge/cmd/l7/main.go`, `lab/scripts/check-path.sh`

**Interfaces:**
- Consumes: `Gateway.Inflight()`, `Gateway.BytesSent()`; L4 metrics; `cmd/l4 --hash --lru` (set through compose env `HASH`, `LRU`).
- Produces: `type Drainer struct{ Server *http.Server; Gateway *Gateway; Delay, Window time.Duration }` with `Draining() bool` and `Drain(ctx context.Context) (cut int64, err error)`: sets draining (admin `/healthz` → 503), waits `Delay`, `Server.Shutdown` with deadline `Window`; on deadline `Server.Close()` and returns `Gateway.Inflight()` at that moment. `cmd/l7` calls it on SIGTERM and exits.
- [ ] **Step 1: Write the failing tests.**
  - `TestDrainLetsStreamsFinish`: one stream of 300 ms in flight, `Delay` 50 ms, `Window` 2 s → stream completes with `message_stop`, `cut == 0`, `Draining()` true from the start.
  - `TestDrainHealthTurns503`: admin `/healthz` → 503 immediately after `Drain` starts, while the main listener still accepts during `Delay`.
  - `TestDrainSendsGOAWAY`: an HTTP/2 client with an open connection; after `Shutdown` begins, a new request on the same client is sent on a new connection (count dials via a custom `DialTLSContext`), and the in-flight one completes.
  - `TestDrainCutsAtWindow`: a 5 s stream, `Window` 200 ms → `cut == 1`, the client sees a broken stream.
- [ ] **Step 2: Run** `cd edge && GOTOOLCHAIN=local go test ./l7/` → FAIL.
- [ ] **Step 3: Implement** `Drainer` and wire SIGTERM in `cmd/l7`.
- [ ] **Step 4: Run** → PASS.
- [ ] **Step 5: Measurement scripts** (each appends JSON to `lab/results.jsonl`; `check-path.sh` gains the 200 KB body request from Review Focus 1):
  - `drain.sh`: 100 streams of `max_tokens` 500 at 20 ms per token (≈ 10 s) pinned to PoP A; after 2 s `docker kill -s TERM l7-a1` (lab window 20 s). Then a second run with 30 s streams. Expected: run 1 `broken == 0, http_errors == 0`, and no new request reaches `l7-a1` after `drain-delay`; run 2 `broken` equals the number of `l7-a1`'s streams, and `l7-a1` logs the same `cut`.
  - `l4-churn.sh`: (a) 50 streams of 15 s; after 3 s `docker exec l4-a2 birdc disable vip` → expected `broken == 0`. (b) Restart PoP A's L4s with `LRU=0` (once `HASH=maglev`, once `HASH=modulo`), 60 streams of 15 s, `docker kill l7-a3` after 3 s → report `broken` fraction: Maglev ≈ 1/3 (≤ 0.45), modulo ≥ 0.55.
  - `dsr.sh`: 20 streams of `max_tokens` 2 000; reads `edge_l4_backend_bytes_total` from both PoP A L4s and `edge_l7_response_bytes_total` from the L7s. Expected: L4 bytes < 10 % of L7 response bytes.
  Run: `lab/scripts/drain.sh && lab/scripts/l4-churn.sh && lab/scripts/dsr.sh`
- [ ] **Step 6: Commit** `feat(edge): add L7 drain and the drain, L4 churn and DSR measurements` (Task 9).

### Task 10: P2C measurement, lab suite and docs

**Files:**
- Create: `edge/l7/sim_test.go`, `lab/scripts/p2c.sh`, `lab/scripts/test-lab.sh`, `edge/README.md`, `edge/README.vi.md`
- Modify: `README.md`, `README.vi.md` (roadmap row and documents), `docs/architecture-guide.html`, `docs/architecture-guide.vi.html` (chapter 8 build box; problem rows met while building)

**Interfaces:**
- Consumes: everything above.
- Produces: `test-lab.sh` runs `up.sh`, `check-path.sh` and every measurement script, checks the thresholds from Tasks 5, 8, 9 and below, prints PASS/FAIL per measurement, exits non-zero on any FAIL.

- [ ] **Step 1: Write the failing test** `TestHerdSimulation`: 10 balancers and 10 backends; each tick, 50 requests arrive at random balancers, each lasting 5 ticks; balancers see backend load refreshed every 5 ticks. Over 1 000 ticks, the mean of the per-tick maximum backend load with `least` is ≥ 2× that with `p2c`. The simulation lives in the test file and uses `NewPolicy` on snapshot `Backend` values.
- [ ] **Step 2: Run** `cd edge && GOTOOLCHAIN=local go test -run Herd ./l7/` → FAIL until the helper exists; then PASS (the policies already exist; the test proves the property).
- [ ] **Step 3: `p2c.sh`.** Set `backend-3` latency to 5× the others' (`/_admin`); for each policy restart PoP A's L7s with `--policy <p>` and run `edgeload --concurrency 30 --requests 600`; print a table of p50/p99 total time. Expected: `p2c` p99 < `random` p99 and < `round-robin` p99.
- [ ] **Step 4: `test-lab.sh`** and a full run: `lab/scripts/test-lab.sh` → every line PASS.
- [ ] **Step 5: Coverage.** `cd edge && GOTOOLCHAIN=local go test -coverprofile=/tmp/c.out ./...` plus the privileged run for `l4`; report handwritten-code coverage (excluding generated `xdp_bpfel.go` and `cmd/` wiring) ≥ 80 %.
- [ ] **Step 6: Docs.** `edge/README.md` (EN) and `.vi.md`: topology, path of a request, how to run, tests, results with the measured numbers from `lab/results.jsonl`. Roadmap row: "Client & Edge Layer — Edge done (Tasks 1–10); Client Web UI next". Handbook chapter 8: a "Built in edge/" box linking the files, problem rows marked "Met" with what happened.
- [ ] **Step 7: Commit** `docs(edge): add Edge Layer README, results and handbook status` (Task 10).
