# Messages API Layer

*[Tiếng Việt](README.vi.md)*

The Messages API Layer of **Build Claude Platform from scratch**: five small Rust
services that put an Anthropic-compatible `POST /v1/messages` in front of the
[Inference Layer](../inference/). This is where text goes in and text comes out.

```
client ──HTTP/SSE──▶ messages :8080 ──gRPC──▶ Inference gateway :7000
                       ├─gRPC─▶ auth :8101 ──────▶ Postgres (keys, orgs)
                       ├─gRPC─▶ ratelimit :8102 ─▶ Redis (Lua token buckets)
                       ├─gRPC─▶ safety :8103  (unary + bidirectional stream)
                       └─SQL──▶ usage_outbox ◀── billing relay ──▶ ledger
```

| Service | What it does | Where |
|---|---|---|
| `messages` | HTTP API (streaming and not, tool use, stop sequences), hand-written BPE tokenizer, ChatML template, stream pipeline (UTF-8 buffer → stop sequences → tool-call parser → safety hold-back → SSE), local auth cache, deny cache and quota lease | `crates/messages` |
| `auth` | API keys stored as SHA-256, per-org limits | `crates/auth` |
| `ratelimit` | Three token buckets per org (requests, input, output tokens per minute) checked and debited atomically by one Lua script | `crates/ratelimit` |
| `safety` | Input classification and a bidirectional stream that judges each window of output (a keyword/regex stand-in for a real model) | `crates/safety` |
| `billing` | Relays the transactional outbox into an idempotent ledger (`SKIP LOCKED`, `ON CONFLICT DO NOTHING`), reconciles the two | `crates/billing` |

Design: [spec](../docs/specs/2026-11-28-messages-api-layer-design.md) ·
build steps: [plan](../docs/plans/2026-11-28-messages-api-layer.md) ·
concepts: [handbook chapter 9](../docs/architecture-guide.html#c9).

## Run it

Needs Docker and the tokenizer from the Inference Layer
(`../inference/scripts/fetch-model.sh`).

```bash
./scripts/up.sh                 # fake model; add --real-model for SmolLM2-135M
source target/dev-keys.env      # in another terminal: PLATFORM_API_KEY, PLATFORM_TINY_KEY
```

```bash
curl -N http://127.0.0.1:8080/v1/messages \
  -H "x-api-key: $PLATFORM_API_KEY" -H "content-type: application/json" \
  -d '{"model": "smollm2-135m-instruct", "max_tokens": 40, "temperature": 0, "stream": true,
       "messages": [{"role": "user", "content": "What is the capital of France?"}]}'
```

With `--real-model` the streamed answer is *"The capital of France is Paris."*

The official Anthropic SDK works against it (it sends the key as
`Authorization: Bearer`, which the API accepts alongside `x-api-key`):

```bash
uv run --no-project --with anthropic python scripts/e2e_sdk.py
```

That script checks a non-streaming message, a streamed message, tool
definitions and results, a prompt-cache hit on a repeated prompt, 401 for an
unknown key and 429 with `retry-after` for a 1-RPM org.

## Tests

```bash
cargo test --workspace          # unit, property and HTTP tests with fakes (no Docker)
./scripts/test-infra.sh         # the same plus real Redis and Postgres
```

98 tests; 84% line coverage with infrastructure enabled
(`cargo llvm-cov --workspace`). The tokenizer is checked against 192
encodings generated with Hugging Face `tokenizers`.

## Measurements

| What | Result |
|---|---|
| Layer overhead (request received → Inference Layer called, fakes, 2 000 requests) | p50 16 µs, p99 24 µs |
| Real model through the whole platform | "The capital of France is Paris." |
| Prefix cache seen by the API | second request: 16 cached prompt tokens |
| Billing after a real run | outbox and ledger agree to the token |

```bash
cargo run --release -p messages --features fakes --bin overhead
./target/release/billing reconcile
```

## Failure behaviour

| Failure | What the client gets |
|---|---|
| Bad JSON, unknown model, `max_tokens` out of range, conversation not starting with a user turn | `400 invalid_request_error` (checked before auth and before quota) |
| Unknown or revoked key | `401 authentication_error` |
| Quota exceeded | `429 rate_limit_error` + `retry-after`; repeats are answered locally until it expires |
| Prompt + `max_tokens` over 8 192 tokens | `400`, no quota reserved |
| Inference Layer overloaded or down | `529 overloaded_error`, reservation refunded |
| auth down | keys seen before keep working; new keys get `503` |
| ratelimit down or slower than 5 ms | fail open |
| safety down | input: `503` (fail closed); output: fail open |
| Output blocked mid-stream | `error` event of type `safety_error`; the blocked text is never sent |
| Postgres down | responses unaffected; usage waits in a bounded queue and is retried |
| Client disconnects | generation stops in the Inference Layer; unused quota refunded; tokens generated are billed |
