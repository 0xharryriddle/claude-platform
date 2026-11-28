# Layer 3 Mini Inference Engine — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build a single Rust binary that runs a gateway + prefill + decode inference cluster over SmolLM2-135M on CPU, with paged KV, prefix caching, continuous batching, backpressure, KV-aware routing, decode-initiated remote prefill, and a benchmark harness.

**Architecture:** One crate `case-studies/claude-platform/inference`, role chosen by `--role`. Each prefill/decode node has one engine thread owning `KvCache` + scheduler + model; tokio gRPC handlers talk to it via channels. Gateway keeps a hint index of block hashes per node fed by `KvEvents` streams.

**Tech Stack:** Rust stable, candle-core / candle-nn / candle-transformers (CPU, same version), tonic + prost, tonic-build + `protoc-bin-vendored` (no system protoc), tokio, rayon, xxhash-rust (xxh3), clap (derive), serde/serde_json, proptest (dev), anyhow.

**Spec:** `case-studies/claude-platform/docs/specs/2026-11-28-layer3-inference-design.md`

## Global Constraints

- All code lives under `case-studies/claude-platform/inference/`; run every command from that directory.
- CPU only; no CUDA features enabled on candle.
- `BLOCK_SIZE = 16` tokens; KV dtype `f32`; pool layout block-major `[block][layer][K|V][kv_head][slot][head_dim]`.
- Block hash: `H_k = xxh3_128(H_{k-1} as 16 LE bytes ‖ tokens as u32 LE)`, `H_{-1} = 0`; only full blocks are hashed.
- Defaults: `--kv-blocks 512`, `--step-tokens 256`, output channel capacity 32, `--pause-timeout 60` (s), admission watermark 5%, `--prefill-threshold 256`, prefill timeout 10 s, KvEvents batch interval 50 ms.
- Model config values (layers, heads, vocab, eos, rope_theta, eps, max ctx) are read from `config.json`, never hard-coded.
- Model weights download (~270 MB) only after explicit user approval.
- Commits: conventional commits, no attribution trailer (user's global git rule).
- Router score in token units: `score = alpha * cached_tokens - beta * queue_tokens`, defaults `alpha = 1.0`, `beta = 1.0` (refines spec §12: both terms in tokens, ratio = relative cost; tune via flags).

## Review Focus

1. Prompt shorter than 16 tokens or an exact multiple of 16 → no full-block hash for a partial tail, and the last full block is still registered after it fills. Test: Task 2 `hash_edges`, Task 6 `exact_multiple_prompt_hits_cache`.
2. Client drops the stream mid-generation → its blocks return to the pool within one step. Test: Task 6 `cancel_on_receiver_drop`, Task 7 `node_client_drop_releases_blocks`.
3. Request that can never fit in the pool (`blocks_needed > kv_blocks`) → fails fast with `ERROR`/`RESOURCE_EXHAUSTED`, never waits forever. Test: Task 6 `oversized_request_errors`, Task 9 `validate_rejects`.
4. Two concurrent requests with the same `request_id` → both complete independently (engine keys work by internal seq id). Test: Task 6 `duplicate_request_ids_ok`.
5. Prefill node returns missing / wrong-sized blocks → decode falls back to local prefill and output equals the no-prefill output. Test: Task 8 `bad_prefill_blocks_fallback`.

---

### Task 1: Crate scaffold, proto, CLI

**Files:**
- Create: `case-studies/claude-platform/inference/Cargo.toml`, `build.rs`, `proto/inference.proto`, `src/main.rs`, `src/cli.rs`, `src/lib.rs`, `case-studies/claude-platform/.gitignore` (`inference/target/`, `inference/models/`)

**Interfaces:**
- Produces: `inference::pb` (tonic-generated module, `tonic::include_proto!("inference")`); `cli::Args` (clap) with `role: Role { Gateway, Prefill, Decode, Bench }` and fields: `listen: String`, `model_dir: PathBuf`, `kv_blocks: usize`, `attn: AttnKind { Gather, Paged }`, `step_tokens: usize`, `pause_timeout: u64`, `no_prefix_cache: bool`, `nodes: Vec<String>`, `prefill_addr: Option<String>`, `prefill_threshold: usize`, `route: Route { Score, Rr }`, `alpha: f64`, `beta: f64`, `max_queue_tokens: usize`, `target: String`, `micro: bool`, `batch: usize`, `requests: usize`, `shared_prefix: f64`, `slow_readers: f64`.

- [ ] **Step 1:** Copy the proto verbatim from spec §8 into `proto/inference.proto`; `build.rs` sets `PROTOC` from `protoc_bin_vendored::protoc_bin_path()` then `tonic_build::compile_protos`.
- [ ] **Step 2:** Write test `cli_parses_defaults` in `src/cli.rs`: `Args::try_parse_from(["inference","--role","decode"])` → `kv_blocks==512, step_tokens==256, prefill_threshold==256, pause_timeout==60, attn==Gather, route==Score`.
- [ ] **Step 3:** Run `cargo test cli_parses_defaults` → FAIL (not defined).
- [ ] **Step 4:** Implement `Args`; `main.rs` dispatches on `role` to `todo!()`-free stubs that print the role and exit 0.
- [ ] **Step 5:** Run `cargo test` → PASS; `cargo run -- --help` lists all roles.
- [ ] **Step 6:** Commit `chore: scaffold inference crate with proto and CLI`.

### Task 2: KV cache — hashing, pool, prefix cache, LRU

**Files:**
- Create: `src/kv.rs`

**Interfaces:**
- Produces:
  - `pub const BLOCK_SIZE: usize = 16; pub type BlockId = u32; pub type BlockHash = u128;`
  - `pub fn block_hashes(tokens: &[u32]) -> Vec<BlockHash>` (full blocks only)
  - `pub struct KvLayout { pub layers: usize, pub kv_heads: usize, pub head_dim: usize }` + `fn block_floats(&self) -> usize`
  - `pub enum Kv { K, V }`
  - `pub struct KvEvents { pub stored: Vec<BlockHash>, pub removed: Vec<BlockHash> }`
  - `pub struct KvCache` with:
    `new(num_blocks: usize, layout: KvLayout, prefix_caching: bool) -> Self`,
    `match_prefix(&mut self, hashes: &[BlockHash]) -> Vec<BlockId>` (longest hit, refcount+1, out of LRU),
    `allocate(&mut self, n: usize) -> Option<Vec<BlockId>>` (all-or-nothing; free list first, then evict LRU oldest → removed event),
    `commit_full(&mut self, block: BlockId, hash: BlockHash)` (no-op if caching off or hash already present),
    `release(&mut self, blocks: &[BlockId])` (refcount-1; 0 & hashed → LRU, 0 & unhashed → free),
    `available(&self) -> usize` (free + evictable), `num_blocks(&self) -> usize`,
    `slot_mut(&mut self, block: BlockId, layer: usize, kv: Kv, head: usize, slot: usize) -> &mut [f32]` (len head_dim),
    `kv_block(&self, block: BlockId, layer: usize, kv: Kv, head: usize) -> &[f32]` (len 16·head_dim),
    `block_data(&self, b: BlockId) -> &[f32]`, `block_data_mut(&mut self, b: BlockId) -> &mut [f32]`,
    `drain_events(&mut self) -> KvEvents`, `snapshot_hashes(&self) -> Vec<BlockHash>`,
    `#[cfg(test)] fn check_invariants(&self)` (free + evictable + in_use == N; every cached hash maps to a block with refcount>0 or in LRU).

- [ ] **Step 1:** Write tests: `hash_edges` (len 15 → 0 hashes; len 16 → 1; len 32 → 2 and `h[1]` differs when only `tokens[0]` changes); `prefix_hit_after_release` (alloc 2, commit both, release, `match_prefix` returns same ids, `available` unchanged in total); `evicts_lru_oldest` (pool 2, fill+release A then B, allocate 1 → evicts A, `drain_events().removed == [hashA]`); `allocate_all_or_nothing` (pool 3, two in use, `allocate(2)` → None and nothing changed); proptest `invariants_hold` over random sequences of allocate/commit/match/release calling `check_invariants` after each; `caching_off_never_hits`.
- [ ] **Step 2:** Run `cargo test kv::` → FAIL.
- [ ] **Step 3:** Implement. LRU = `BTreeMap<u64 tick, BlockId>` + `tick_of[block]`; refcount `Vec<u32>`; `hash_of: Vec<Option<BlockHash>>`.
- [ ] **Step 4:** Run `cargo test kv::` → PASS.
- [ ] **Step 5:** Commit `feat: paged KV cache with block-hash prefix cache and LRU eviction`.

### Task 3: Attention trait + gather kernel (A)

**Files:**
- Create: `src/attention/mod.rs`, `src/attention/gather.rs`

**Interfaces:**
- Consumes: `KvCache::kv_block`, `BLOCK_SIZE`, `BlockId`.
- Produces:
  - `pub struct SeqMeta { pub q_start: usize, pub q_len: usize, pub ctx_len: usize, pub block_table: Vec<BlockId> }` — query row `j` of this seq is absolute position `ctx_len - q_len + j` and attends causally to positions `0..=that`.
  - `pub struct BatchMeta { pub seqs: Vec<SeqMeta> }`
  - `pub trait Attention: Send { fn forward(&self, q: &Tensor, layer: usize, batch: &BatchMeta, kv: &KvCache) -> candle_core::Result<Tensor>; }` with `q` and output `[total_q, n_heads, head_dim]` f32; scale `1/sqrt(head_dim)`.
  - `pub fn make_attention(kind: AttnKind, n_heads: usize, n_kv_heads: usize) -> Box<dyn Attention>`
  - `pub struct GatherAttention`
  - `#[cfg(test)] pub fn reference_attention(q: &[f32], k: &[f32], v: &[f32], ...) -> Vec<f32>` — plain-loop oracle over contiguous K,V for one seq (test helper shared with Task 4).

- [ ] **Step 1:** Write test `gather_matches_reference`: 9 q-heads, 3 kv-heads, head_dim 64, one layer, two seqs (ctx 20 / q_len 20, ctx 37 / q_len 1) with random K,V written via `slot_mut` into non-contiguous blocks; compare against `reference_attention`, max abs diff < 1e-4.
- [ ] **Step 2:** Run → FAIL.
- [ ] **Step 3:** Implement `GatherAttention`: per seq copy blocks into `[ctx, kv_heads, d]`, repeat kv heads to n_heads, candle `matmul` + causal mask + `softmax_last_dim` + `matmul`, concat over seqs.
- [ ] **Step 4:** Run → PASS.
- [ ] **Step 5:** Commit `feat: attention trait and gather kernel`.

### Task 4: Paged kernel (B)

**Files:**
- Create: `src/attention/paged.rs`

**Interfaces:**
- Consumes: Task 3 trait, `SeqMeta`, `reference_attention`.
- Produces: `pub struct PagedAttention` implementing `Attention`.

- [ ] **Step 1:** Write proptest `paged_equals_gather`: random 1–4 seqs, ctx 1–200, q_len 1..=ctx, random block tables (shuffled block ids), random K,V; outputs of A and B differ < 1e-4. Plus `paged_matches_reference` (same fixture as Task 3).
- [ ] **Step 2:** Run → FAIL.
- [ ] **Step 3:** Implement: `rayon` over (seq, head); for each query row walk block table reading `kv.kv_block(.., head / (n_heads/n_kv_heads))` directly; online softmax:

```text
m = -inf; l = 0; acc = 0
for each key position p <= qpos:
    s = dot(q, k_p) * scale
    m_new = max(m, s); c = exp(m - m_new)
    l = l * c + exp(s - m_new); acc = acc * c + exp(s - m_new) * v_p; m = m_new
out = acc / l
```
- [ ] **Step 4:** Run → PASS.
- [ ] **Step 5:** Commit `feat: zero-copy paged attention kernel with online softmax`.

### Task 5: Model — config, Llama forward, fake model, weights script

**Files:**
- Create: `src/model.rs`, `scripts/fetch-model.sh`

**Interfaces:**
- Consumes: `Attention`, `BatchMeta`, `KvCache::slot_mut`, `KvLayout`.
- Produces:
  - `#[derive(Deserialize)] pub struct ModelConfig { vocab_size, hidden_size, num_hidden_layers, num_attention_heads, num_key_value_heads, intermediate_size, rope_theta: f64, rms_norm_eps: f64, max_position_embeddings, eos_token_id: u32, tie_word_embeddings: bool }` + `fn head_dim(&self) -> usize`, `fn kv_layout(&self) -> KvLayout`, `fn load(dir: &Path) -> anyhow::Result<Self>`
  - `pub struct ForwardBatch { pub tokens: Vec<u32>, pub positions: Vec<u32>, pub meta: BatchMeta }`
  - `pub trait Model: Send { fn config(&self) -> &ModelConfig; fn forward(&mut self, batch: &ForwardBatch, kv: &mut KvCache) -> anyhow::Result<Vec<Vec<f32>>>; }` — returns one logits row (len vocab) per seq, for its last query token; writes K,V of every input token into its slot.
  - `pub struct LlamaModel` + `fn load(dir: &Path, attn: Box<dyn Attention>) -> anyhow::Result<Self>`
  - `pub struct FakeModel { cfg: ModelConfig }` + `fn new(vocab: u32, eos: u32) -> Self` — logits one-hot at `(last_token + 1) % vocab`; tiny layout (1 layer, 1 kv head, head_dim 4).

- [ ] **Step 1:** `scripts/fetch-model.sh` downloads `config.json`, `model.safetensors`, `tokenizer.json` of `HuggingFaceTB/SmolLM2-135M-Instruct` into `models/smollm2-135m/` via `curl -fL` from `https://huggingface.co/<repo>/resolve/main/<file>`. **Ask the user before running it.** After download, check `config.json` against spec §2/§4 numbers; if they differ, update spec §4 KV sizing and note it in the commit.
- [ ] **Step 2:** Write tests: `config_parses` (from a JSON literal); `fake_model_next_token`; `#[ignore]`-unless-`MODEL_DIR` test `logits_match_candle_reference`: prompt of 40 token ids, prefill in one batch with `--attn gather` and again with `paged`, compare last-token logits with `candle_transformers::models::llama` run on the same ids — max abs diff < 1e-4 for both; then decode 5 greedy steps one token at a time and require identical tokens to the reference.
- [ ] **Step 3:** Run `cargo test model::` → FAIL; `MODEL_DIR=models/smollm2-135m cargo test -- --ignored logits_match` → FAIL.
- [ ] **Step 4:** Implement `LlamaModel` per spec §6 (RoPE uses `positions`, non-interleaved halves as in HF Llama; `lm_head` only on rows `q_start + q_len - 1`).
- [ ] **Step 5:** Run both commands → PASS.
- [ ] **Step 6:** Commit `feat: Llama forward over paged KV with fake model for tests`.

### Task 6: Scheduler / engine thread

**Files:**
- Create: `src/scheduler.rs`

**Interfaces:**
- Consumes: `Model`, `KvCache`, `block_hashes`, `ForwardBatch`, `SeqMeta`.
- Produces:
  - `pub struct EngineConfig { pub step_tokens: usize, pub out_capacity: usize, pub pause_timeout: Duration, pub watermark: f32 }` (`Default` = 256, 32, 60 s, 0.05)
  - `pub struct GenRequest { pub request_id: String, pub token_ids: Vec<u32>, pub max_tokens: u32, pub temperature: f32, pub seed: u64, pub prefill_addr: Option<String> }`
  - `pub enum FinishReason { Stop, Length, Cancelled, Error }`; `pub struct FinishInfo { pub reason, pub prompt_tokens: u32, pub cached_tokens: u32, pub output_tokens: u32 }`
  - `pub enum GenEvent { Token(u32), Finish(FinishInfo) }`
  - `pub struct PrefillJob { pub seq_id: u64, pub addr: String, pub token_ids: Vec<u32>, pub missing_blocks: Vec<u32> }`
  - `pub enum EngineMsg { Generate { req: GenRequest, out: tokio::sync::mpsc::Sender<GenEvent> }, Prefill { token_ids: Vec<u32>, missing_blocks: Vec<u32>, out: tokio::sync::mpsc::Sender<anyhow::Result<(u32, Vec<f32>)>> }, KvReady { seq_id: u64, blocks: Vec<(u32, Vec<f32>)> }, KvFailed { seq_id: u64 }, Stats(tokio::sync::oneshot::Sender<StatsSnapshot>) }`
  - `pub struct StatsSnapshot` (fields = proto `NodeStats`)
  - `pub struct EngineHandle { pub tx: std::sync::mpsc::Sender<EngineMsg>, kv_events: Arc<Mutex<KvEvents>>, snapshot: Arc<Mutex<Vec<BlockHash>>> }` + `pub fn spawn_engine(model: Box<dyn Model>, kv: KvCache, cfg: EngineConfig, prefill_jobs: tokio::sync::mpsc::UnboundedSender<PrefillJob>) -> EngineHandle`; KV events are pulled by `EngineHandle::drain_kv_events(&self) -> KvEvents` (engine pushes into a `Mutex<KvEvents>` after each step) and `snapshot(&self) -> Vec<BlockHash>`.
  - Engine idles on `recv_timeout(5ms)` when nothing is runnable.

Behaviour per spec §5 (queues, step order, preemption order, recompute, timing). `Prefill` msgs run as prefill-only seqs (no sampling) and on completion send the requested blocks then release. `prefill_addr` set ⇒ seq allocates blocks for its uncached part, enters `AwaitingKv`, pushes a `PrefillJob`; `KvReady` copies blocks into those ids (wrong count or wrong length ⇒ treat as `KvFailed`); `KvFailed` ⇒ seq becomes a normal local-prefill seq.

- [ ] **Step 1:** Write tests (all with `FakeModel`, small pools): `streams_tokens_and_finishes_length`; `stops_on_eos`; `second_request_hits_cache` (`cached_tokens == 32` for a 40-token shared prompt); `exact_multiple_prompt_hits_cache` (32-token prompt sent twice ⇒ second has `cached_tokens == 16`, see rule*); `slow_reader_paused_others_progress` (one receiver never read, another finishes; stats `paused == 1`); `pool_full_preempts_and_recomputes` (pool sized so 3rd seq forces preemption; all three eventually finish with correct token sequences and the preempted one reports a cache hit on resume); `cancel_on_receiver_drop` (drop receiver, within 3 steps `kv.available()` returns to N); `oversized_request_errors` (prompt needing > N blocks ⇒ `Finish{Error}` immediately); `duplicate_request_ids_ok`; `pause_timeout_cancels` (timeout 50 ms); `prefill_msg_returns_requested_blocks`; `kv_failed_falls_back_local`.
  *Rule: `match_prefix` is applied to `block_hashes(&tokens[..len-1])` so the last prompt token is always computed to produce logits.
- [ ] **Step 2:** Run `cargo test scheduler::` → FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run → PASS.
- [ ] **Step 5:** Commit `feat: continuous-batching engine with backpressure and preemption`.

### Task 7: Node gRPC service (decode/prefill roles)

**Files:**
- Create: `src/node.rs`; Modify: `src/main.rs` (wire `Decode`/`Prefill` roles), `src/lib.rs`
- Test: `tests/node.rs`

**Interfaces:**
- Consumes: `EngineHandle`, `EngineMsg`, `pb::*`, `make_attention`, `LlamaModel`/`FakeModel`.
- Produces: `pub async fn serve_node(addr: SocketAddr, engine: EngineHandle, prefill_jobs: UnboundedReceiver<PrefillJob>) -> anyhow::Result<()>`; `pub fn build_engine(args: &Args) -> anyhow::Result<(EngineHandle, UnboundedReceiver<PrefillJob>)>`; test helper `pub async fn spawn_test_node(fake: bool) -> (SocketAddr, JoinHandle<()>)`.
  - `Generate`: forwards to engine, maps `GenEvent` → `GenerateEvent`.
  - `KvEvents`: first message `snapshot=true` with all hashes, then every 50 ms a batch of `drain_kv_events` + `queue_tokens` + `free_blocks` (sent even if empty, serves as heartbeat).
  - `Stats`: from `EngineMsg::Stats`.
  - `Prefill`: from `EngineMsg::Prefill`, each block → `KvBlock { block_index, data: f32 LE bytes }`.

- [ ] **Step 1:** Write tests: `node_generate_streams` (fake model, 5 tokens + Finish LENGTH); `node_kv_events_snapshot_then_stored` (subscribe, first batch snapshot empty, after one request a batch with `stored` non-empty); `node_client_drop_releases_blocks` (drop stream after 1 token; Stats eventually shows running+paused == 0 and free_blocks == N); `node_stats_counts_tokens`.
- [ ] **Step 2:** Run `cargo test --test node` → FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run → PASS.
- [ ] **Step 5:** Commit `feat: node gRPC service with KV event stream`.

### Task 8: Decode-initiated remote prefill

**Files:**
- Modify: `src/node.rs` (prefill job worker)
- Test: `tests/remote_prefill.rs`

**Interfaces:**
- Consumes: `PrefillJob`, `EngineMsg::{KvReady, KvFailed}`, `pb::node_client::NodeClient`.
- Produces: `async fn run_prefill_jobs(rx: UnboundedReceiver<PrefillJob>, engine: Sender<EngineMsg>)` — per job: connect, call `Prefill`, collect blocks with a 10 s overall timeout, send `KvReady` or `KvFailed`.

- [ ] **Step 1:** Write tests (fake models, two nodes in-process): `remote_prefill_used` (decode request with `prefill_addr` → prefill node Stats `prompt_tokens > 0`, output identical to a run without prefill_addr); `prefill_unreachable_fallback` (addr of a closed port ⇒ still completes, same output); `bad_prefill_blocks_fallback` (test prefill server stub returning one block with wrong byte length ⇒ same output as local).
- [ ] **Step 2:** Run `cargo test --test remote_prefill` → FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run → PASS.
- [ ] **Step 5:** Commit `feat: decode-initiated remote prefill with local fallback`.

### Task 9: Gateway — index, routing, validation, shedding

**Files:**
- Create: `src/gateway.rs`; Modify: `src/main.rs`
- Test: unit tests in `src/gateway.rs`, `tests/gateway.rs`

**Interfaces:**
- Consumes: `block_hashes`, `pb::*`, `ModelConfig::load` (for vocab/max ctx), node clients.
- Produces:
  - `pub type NodeId = usize;`
  - `pub struct ClusterIndex` with `apply(&mut self, node: NodeId, batch: &pb::KvEventBatch)` (snapshot ⇒ replace node's set), `remove_node(&mut self, node: NodeId)`, `cached_blocks(&self, node: NodeId, hashes: &[BlockHash]) -> usize` (leading run), `queue_tokens(&self, node) -> u32`, `live_nodes(&self) -> Vec<NodeId>`.
  - `pub fn choose_node(index: &ClusterIndex, hashes: &[BlockHash], route: Route, alpha: f64, beta: f64, rr: &mut usize) -> Option<NodeId>` (pure).
  - `pub fn validate(req: &pb::GenerateRequest, cfg: &ModelConfig, kv_blocks: usize) -> Result<(), tonic::Status>`
  - `pub async fn serve_gateway(args: &Args) -> anyhow::Result<()>` — one subscriber task per node (reconnect with exponential backoff 100 ms → 5 s, `remove_node` on disconnect); routes `Generate`; sets `prefill_addr` when `prompt_len - cached_blocks*16 > prefill_threshold`; sheds with `RESOURCE_EXHAUSTED` when every live node's `queue_tokens > max_queue_tokens` or no node is live.

- [ ] **Step 1:** Write unit tests: `choose_prefers_cache` (node 1 has 3 cached blocks, equal queues ⇒ 1); `choose_penalizes_queue` (node 1 cached 2 blocks=32 tokens but queue 500, node 0 queue 0 ⇒ 0); `rr_cycles`; `snapshot_replaces`; `remove_node_clears`; `validate_rejects` (token id ≥ vocab, `max_tokens == 0`, `len + max_tokens > max_position_embeddings`, blocks needed > kv_blocks — each a distinct `Status` code per spec §9). Integration (`tests/gateway.rs`, fake nodes): `routes_shared_prefix_to_same_node` (2nd request lands on same node, `cached_tokens > 0`); `node_down_reroutes` (abort one node task, next request succeeds on the other); `sheds_when_overloaded` (`max_queue_tokens 0` with a long-running request ⇒ `RESOURCE_EXHAUSTED`); `long_uncached_prompt_uses_prefill`.
- [ ] **Step 2:** Run `cargo test gateway` → FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run → PASS.
- [ ] **Step 5:** Commit `feat: KV-aware gateway router with hint index and load shedding`.

### Task 10: Bench, launch script, real-model smoke

**Files:**
- Create: `src/bench.rs`, `scripts/up.sh`, `README.md` (in `case-studies/claude-platform/inference/`: how to fetch, run, and the 5 experiments from spec §7)
- Modify: `src/main.rs`
- Test: `tests/smoke.rs`

**Interfaces:**
- Consumes: `GatherAttention`, `PagedAttention`, `KvCache`, `pb::gateway_client`, `pb::node_client` (Stats).
- Produces: `pub fn run_micro() -> Vec<MicroResult>` (`MicroResult { kernel, ctx, batch, micros, gbps }`, ctx ∈ {128,512,1024,2048,4096}, batch ∈ {1,4,16,32}, plus measured memcpy GB/s); `pub async fn run_macro(args: &Args) -> MacroResult` (TTFT p50/p99, TPOT p50, tokens/s, cache hit rate = Σcached/Σprompt, step breakdown % from node Stats deltas). Both print a table and append JSON lines to `bench-results.jsonl`.
- `scripts/up.sh` starts prefill :7100, decode :7200/:7201, gateway :7000 with pass-through extra flags; Ctrl-C kills all.

- [ ] **Step 1:** Write `tests/smoke.rs` (`#[ignore]` unless `MODEL_DIR`): start full cluster in-process with real model, send fixed 20-token prompt greedy `max_tokens 16` twice ⇒ identical token sequences, second `cached_tokens > 0`. Unit test `micro_runs_small` (ctx 128, batch 1, both kernels produce a result).
- [ ] **Step 2:** Run → FAIL.
- [ ] **Step 3:** Implement bench + script + README.
- [ ] **Step 4:** Run `cargo test` and `MODEL_DIR=models/smollm2-135m cargo test -- --ignored` → PASS; run `cargo run --release -- --role bench --micro` and one macro run via `scripts/up.sh` → tables print.
- [ ] **Step 5:** Coverage: if `cargo llvm-cov` is installed run `cargo llvm-cov --summary-only` and report % (target 80%); if not installed, ask the user before installing.
- [ ] **Step 6:** Commit `feat: benchmark harness, launch script and smoke test`.
