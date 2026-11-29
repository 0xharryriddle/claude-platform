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
| **Messages API Layer** ([`api/`](api/)) | Five Rust services: Anthropic-compatible `/v1/messages` with streaming and tool use, hand-written BPE tokenizer, two-tier rate limiting (Redis Lua + local lease), safety hold-back over a bidirectional stream, transactional billing outbox | Done (Tasks 1–10), see its [README](api/README.md) |
| **Managed Agents Layer** ([`agents/`](agents/)) | Go services: durable agent loop over a fenced Postgres event log, crash recovery with idempotency keys, Docker sandbox, TLS-terminating egress proxy (allowlist, SSRF guard, credential injection from a vault), OpenTelemetry traces | Done (Tasks 1–11), see its [README](agents/README.md) |
| Client & Edge Layer ([`edge/`](edge/), [`lab/`](lab/)) | **Edge:** packet-level container lab with anycast over BGP (BIRD), an XDP L4 load balancer (Maglev, flow table, IP-in-IP, Direct Server Return) and a Go L7 gateway (TLS 1.3, P2C, outlier ejection, draining). **Client** ([`web/`](web/)): Svelte chat UI with conversation branches and a per-request inspector, served by a Go BFF that holds the key and reports upstream timings | Done: Edge (Tasks 1–10) and Client Web UI (Tasks 1–8), see the [Edge](edge/README.md) and [Web UI](web/README.md) READMEs |

## Documents

- [Architecture handbook](docs/architecture-guide.html) ([Tiếng Việt](docs/architecture-guide.vi.html)):
  the whole system, how the layers communicate, the problems you will hit and
  how to solve them, with exercises.
- [Inference Layer spec](docs/specs/2026-11-28-layer3-inference-design.md)
- [Inference Layer plan](docs/plans/2026-11-28-layer3-inference.md)
- [Managed Agents Layer spec](docs/specs/2026-11-29-managed-agents-layer-design.md)
- [Managed Agents Layer plan](docs/plans/2026-11-29-managed-agents-layer.md)
- [Edge Layer spec](docs/specs/2026-11-29-edge-layer-design.md)
- [Edge Layer plan](docs/plans/2026-11-29-edge-layer.md)
- [Client Web UI spec](docs/specs/2026-11-29-client-web-ui-design.md)
- [Client Web UI plan](docs/plans/2026-11-29-client-web-ui.md)

## Try it

Talk to the model through the whole platform (Docker required):

```bash
cd api && ./scripts/up.sh --real-model
```

Then follow [api/README.md](api/README.md#run-it). To run the Inference Layer alone:

```bash
cd inference
cargo test                    # all tests, no weights needed
./scripts/up.sh --fake-model  # run the whole cluster
./scripts/fetch-model.sh      # SmolLM2-135M (~270 MB) into models/
```
