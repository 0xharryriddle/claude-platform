# Inference Layer: a mini LLM inference engine

*[Tiếng Việt](README.vi.md)*

The Inference Layer of **Build Claude Platform from scratch** is a small, CPU-only
Rust engine that serves [SmolLM2-135M](https://huggingface.co/HuggingFaceTB/SmolLM2-135M-Instruct).
It uses the same mechanisms as production inference stacks, kept small enough
to read in an afternoon.

| Mechanism | Where | Production counterpart |
|---|---|---|
| Paged KV cache, block-hash prefix cache, LRU eviction | `src/kv.rs` | vLLM PagedAttention, SGLang RadixAttention |
| Two attention kernels: gather (framework ops) vs paged (custom, online softmax) | `src/attention/` | FlashAttention / paged-attention kernels |
| Llama forward pass (GQA, RoPE, RMSNorm, SwiGLU) on candle | `src/model.rs` | model runners |
| Continuous batching, chunked prefill, backpressure, preemption with recompute | `src/scheduler.rs` | vLLM / SGLang schedulers |
| Node gRPC service with a KV event stream | `src/node.rs` | engine workers |
| Decode-initiated disaggregated prefill with local fallback | `src/node.rs` | NVIDIA Dynamo, Mooncake |
| KV-aware router with load shedding | `src/gateway.rs` | Dynamo router, llm-d |
| Benchmarks | `src/bench.rs` | — |

The design is in [the spec](../docs/specs/2026-11-28-layer3-inference-design.md),
the step-by-step build in [the plan](../docs/plans/2026-11-28-layer3-inference.md).

## Topology

```
client ──gRPC──▶ gateway :7000 ──▶ decode :7200 ─┐
                  (routes by       decode :7201 ─┼──▶ prefill :7100
                   cached prefix)   (pull KV for long prompts)
```

One binary, role chosen by `--role gateway|decode|prefill|bench`.

## Quick start

```bash
cargo test                          # unit, property and integration tests (fake model)
./scripts/up.sh --fake-model        # whole cluster without weights
```

With the real model (~270 MB download):

```bash
./scripts/fetch-model.sh            # into models/smollm2-135m/
./scripts/up.sh --attn paged        # real cluster
MODEL_DIR=models/smollm2-135m cargo test --release -- --ignored --test-threads=1   # real-model tests
```

The engine takes token ids, not text: there is no tokenizer in this layer
(it belongs to the Messages API layer).

## Benchmarks

```bash
./target/release/inference --role bench --micro                  # kernels
./target/release/inference --role bench \
  --nodes 127.0.0.1:7200,127.0.0.1:7201 --requests 64 --batch 8   # cluster (after up.sh)
```

Results are printed and appended to `bench-results.jsonl`.

| Experiment | Flags | Question |
|---|---|---|
| Runtime overhead | `--batch 1` vs `--batch 32` | How much time outside compute at small batch? |
| Framework vs native kernel | `--attn gather` vs `--attn paged` | From which context length does the custom kernel pay off? |
| Prefix cache | `--no-prefix-cache` | How much TTFT does a shared system prompt save? |
| Router | `--route rr` vs `--route score` | Cache-aware routing vs round robin? |
| Disaggregation | `--prefill-threshold` (huge = off) | When does separate prefill help? |

### First results (laptop CPU, release build)

Attention for one decode step (SmolLM2 shape: 9 query heads, 3 KV heads, d = 64),
memcpy bandwidth 34 GB/s on the same machine:

| ctx × batch | gather | paged | speed-up |
|---|---|---|---|
| 128 × 1 | 568 µs | 40 µs | 14× |
| 1024 × 16 | 14.4 ms | 2.2 ms | 6.6× |
| 4096 × 32 | 95.5 ms | 17.3 ms | 5.5× |

The paged kernel reads KV straight from the pool and reaches roughly 10–13 GB/s,
about a third of memcpy. The gather kernel spends most of its time copying
blocks into a contiguous tensor first. That copy is the cost of "use the
framework" vs "own the stack" in decode, which is memory-bound.

## Failure handling

| Failure | Behaviour |
|---|---|
| Client disconnects | Sequence cancelled; its KV blocks return to the pool within a step |
| Slow client | Sequence paused (keeps KV, no compute), cancelled after `--pause-timeout` |
| Pool full | Newest sequence preempted, recomputed later from the prefix cache |
| Prefill node down / slow / bad data | Decode node prefills locally (10 s timeout) |
| Decode node down | Gateway drops it from the index; reconnects with backoff 100 ms → 5 s |
| Every node overloaded | Gateway returns `RESOURCE_EXHAUSTED` |
| Request that can never fit | Rejected up front (`INVALID_ARGUMENT` / `RESOURCE_EXHAUSTED`) |
