# Build Claude Platform from scratch

*[Tiếng Việt](README.vi.md)*

A learning project: rebuild, in minimal form, the architecture of an AI platform
like Anthropic's Claude Platform, from the network edge down to the inference
engine.

The goal is to understand and prove each mechanism, not to ship a framework:

- every mechanism has a test that proves it;
- every trade-off has a measurement.

For production use, look at vLLM, SGLang, mistral.rs, NVIDIA Dynamo, Envoy,
Temporal and friends.

## Roadmap

| Layer | Scope | Status |
|---|---|---|
| **Inference Layer** ([`inference/`](inference/)) | Mini inference engine in Rust + candle, CPU, SmolLM2-135M: paged KV cache with prefix caching, two attention kernels (gather vs paged), continuous batching, disaggregated prefill, KV-aware router | Done (Tasks 1–10), see its [README](inference/README.md) |
| Messages API Layer | Rust: two-tier rate limiter, tokenizer, safety filter, SSE streaming, billing | Not started |
| Managed Agents Layer | Go: durable agent runtime, event log, sandbox, egress proxy | Not started |
| Client & Edge Layer | Anycast, L4 Maglev load balancing, L7 P2C and draining | Not started |

## Documents

- [Architecture handbook](docs/architecture-guide.html) ([Tiếng Việt](docs/architecture-guide.vi.html)):
  the whole system, how the layers communicate, the problems you will hit and
  how to solve them, with exercises.
- [Inference Layer spec](docs/specs/2026-11-28-layer3-inference-design.md)
- [Inference Layer plan](docs/plans/2026-11-28-layer3-inference.md)

## Try it (Inference Layer)

```bash
cd inference
cargo test                    # all tests, no weights needed
./scripts/up.sh --fake-model  # run the whole cluster
./scripts/fetch-model.sh      # SmolLM2-135M (~270 MB) into models/
```
