# Messages API Layer — Design Spec

- **Date:** 2026-11-28
- **Status:** Design approved in conversation; written spec awaiting review
- **Scope:** Second sub-project of *Build Claude Platform from scratch*. Builds the Messages API Layer in front of the finished Inference Layer (`inference/`). Front-door/shadow migration, the Managed Agents Layer and the Client & Edge Layer are later sub-projects.
- **Handbook:** chapter 9 (mechanisms), chapters 4–6 (communication and semantics)

## 1. Goals

Build the layer that turns an HTTP request into a safe, rate-limited, billed inference call, as a set of small Rust services that communicate over gRPC and through a database, with the same architecture as a production API tier but minimal enough to learn from.

This is the first layer where a person can **type text and read text back** from the model.

**Success criteria**

1. `curl` and the official Anthropic Python SDK (`base_url` pointed at the local service) can send "What is the capital of France?" and receive a streamed text answer from SmolLM2-135M.
2. The SSE event sequence and the non-streaming JSON response follow the Anthropic Messages API format closely enough that the official SDK parses them, including `tool_use` content blocks.
3. Exceeding a quota returns `429` with `retry-after`; the ledger bills the right token counts, including for clients that disconnect mid-stream; two billing relays running at once never double-bill.
4. A small benchmark reports this layer's own overhead (HTTP received → gRPC sent to the Inference Layer, p50/p99).
5. English README with a Vietnamese companion; handbook chapter 9 marked with build status.

**Non-goals**

- Front-door and shadow traffic (no legacy system to migrate from yet; a later sub-project).
- Images, documents, citations, extended thinking, explicit `cache_control` (prompt caching is implicit, via the Inference Layer's prefix cache).
- A real safety model (the classifier is a keyword/regex fake; the mechanism is what matters).
- Model quality, especially tool-calling quality of a 135M model.
- TLS/mTLS between services (noted as production work).

## 2. Decisions taken during design

| Question | Decision |
|---|---|
| Scope | Core + infrastructure: HTTP/SSE, auth, tokenizer, two-tier rate limiter, stream orchestrator, billing outbox, safety hold-back. Migration front door deferred |
| Infrastructure | Real Redis and Postgres via `docker compose` |
| API surface | Anthropic Messages API compatible subset, **including tool use** |
| Process layout | **Multiple services**, one crate and one binary per service, in a Cargo workspace `api/` |
| Tokenizer | Hand-written byte-level BPE, verified against fixtures generated once from Hugging Face `tokenizers` |

## 3. Architecture

```
client ──HTTP/SSE──▶ messages :8080 ──gRPC──▶ Inference gateway :7000
                       │  (axum)
                       ├─gRPC─▶ auth :8101 ──────▶ Postgres  schema auth
                       ├─gRPC─▶ ratelimit :8102 ─▶ Redis (Lua)
                       ├─gRPC─▶ safety :8103  (unary + bidi stream)
                       └─SQL──▶ Postgres messages.usage_outbox ◀── billing (relay) ──▶ billing.ledger
```

| Service | Responsibility | Storage | Communication |
|---|---|---|---|
| `messages` | `POST /v1/messages` (stream and non-stream, tool use). Owns the tokenizer, chat template, stream orchestrator, and the **local tier** of auth and rate limiting | `messages.usage_outbox` | HTTP in; gRPC out to auth, ratelimit, safety, Inference Layer; SQL to its outbox |
| `auth` | `VerifyKey(sha256)` → org and limits; CLI to create orgs and keys | `auth.orgs`, `auth.api_keys` | gRPC unary |
| `ratelimit` | Token buckets per org on three dimensions; `Reserve`, `Refund`, `Lease` | Redis | gRPC unary |
| `safety` | `ClassifyInput` (unary), `ClassifyOutput` (bidirectional stream) with a fake classifier | — | gRPC |
| `billing` | Outbox relay into an idempotent ledger; `reconcile` command | `billing.ledger` (reads `messages.usage_outbox`) | SQL only |

Each service owns its Postgres schema and migrations. The billing relay reading `messages.usage_outbox` directly is a deliberate simplification of "the producer's relay publishes to a durable log, billing consumes it"; it keeps the transactional-outbox lesson without adding a message broker.

### 3.1 Workspace layout

```
api/
  Cargo.toml                 # [workspace], shared target/ and Cargo.lock; debug = 0
  proto/platform.proto       # internal service contracts (§6)
  docker-compose.yml         # redis:7-alpine, postgres:16-alpine
  scripts/up.sh              # Docker + Inference Layer + the five services
  crates/
    proto/      # generated code: platform.proto + ../inference/proto/inference.proto (client)
    common/     # config, error envelope, gRPC server runner, shutdown, test helpers
    messages/   auth/   ratelimit/   safety/   billing/
```

## 4. The `messages` service

### 4.1 Request lifecycle

```
POST /v1/messages
 1. parse + validate JSON                                     → 400 invalid_request_error
 2. auth: local cache (TTL 60 s, negative TTL 30 s) ─miss→ auth.VerifyKey   → 401 authentication_error
 3. render ChatML: system + tool definitions + messages
 4. tokio::join!(tokenizer.encode, safety.ClassifyInput)       → 400 if blocked
 5. rate limit: local deny cache → local lease → ratelimit.Reserve
      cost = {requests: 1, input: prompt_tokens, output: max_tokens} → 429 + retry-after
 6. Inference gateway.Generate(token_ids, max_tokens, temperature)
 7. stream orchestrator (one tokio task per request):
      token id → bytes → UTF-8 buffer → stop sequences → tool-call parser
      → hold-back window (8 tokens) via safety.ClassifyOutput → SSE events; ping every 15 s
 8. on finish / cancel / error: ratelimit.Refund(max_tokens − output) and an outbox row
```

Non-streaming requests (`stream: false`) run the same orchestrator and fold its events into one `Message` JSON.

### 4.2 HTTP API (Anthropic-compatible subset)

- `POST /v1/messages`, header `x-api-key`; `anthropic-version` accepted and ignored.
- Request fields: `model` (must equal the configured model name), `max_tokens` (1 to the configured limit), `messages`, `system` (string or text blocks), `tools` (`name`, `description`, `input_schema`), `tool_choice` (`auto` or `none`), `stop_sequences`, `temperature` (0–1), `stream`, `metadata` (ignored).
- Message content: a string, or blocks of type `text`, `tool_use` (assistant turns), `tool_result` (user turns). Any other block type → `400`.
- Response headers: `request-id`; on 429 also `retry-after` (seconds).
- Errors: `{"type":"error","error":{"type":"<type>","message":"<safe message>"}}`, with the `request_id` in the message; never internal details.
- Stream events: `message_start` (with `usage.input_tokens`, `usage.cache_read_input_tokens`), `content_block_start`, `content_block_delta` (`text_delta` or `input_json_delta`), `content_block_stop`, `message_delta` (`stop_reason`, `usage.output_tokens`), `message_stop`, `ping`, `error`.
- `stop_reason`: `end_turn` (EOS), `max_tokens`, `stop_sequence` (with `stop_sequence` set), `tool_use`.

### 4.3 Tokenizer

- Loads `tokenizer.json` (byte-level BPE, 49 152 tokens, 48 900 merges).
- Special tokens (`<|im_start|>`, `<|im_end|>`, `<|endoftext|>`, …) are split out before pre-tokenisation.
- Pre-tokenisation: individual digits, then the GPT-2 pattern implemented by hand as a character-class scanner (the pattern's `\s+(?!\S)` lookahead is not supported by the `regex` crate).
- Bytes → unicode with the GPT-2 byte table, BPE merges by rank, per-word LRU cache.
- `decode_bytes(id) -> &[u8]` for streaming (text is assembled by the UTF-8 buffer, §4.5).
- Verified against ~200 fixture strings (English, Vietnamese, emoji, code, digits, whitespace runs) whose ids are generated once by `scripts/gen-tokenizer-fixtures.py` (run with `uv run --with tokenizers`) and committed.

### 4.4 Chat template and tool use

- ChatML, as used by SmolLM2: `<|im_start|>{role}\n{content}<|im_end|>\n`, ending with `<|im_start|>assistant\n`.
- With tools, the system prompt gains a tool section listing each tool's JSON schema and the instruction to answer with `<tool_call>{"name": …, "arguments": {…}}</tool_call>`.
- Assistant `tool_use` blocks render as `<tool_call>…</tool_call>`; user `tool_result` blocks render as `<tool_response>…</tool_response>`.
- `tool_choice: none` omits the tool section.

### 4.5 Stream orchestrator

Pipeline per request, each stage a small pure state machine with its own tests:

1. **UTF-8 buffer:** appends token bytes, emits only the longest valid UTF-8 prefix, keeps the rest (a character split across tokens is never emitted in halves).
2. **Stop sequences:** keeps the last `max(len(stop)) − 1` characters back; on a match, emits text up to the match, then drops the gRPC stream (cancellation reaches the engine) and finishes with `stop_sequence`.
3. **Tool-call parser:** states `Text → MaybeTag → InTool → Text`. Text that could be the start of `<tool_call>` is held until it is or is not; inside a tag, the parser buffers until the `"name"` value is complete, emits `content_block_start` for a `tool_use` block (with a generated `toolu_…` id), then streams the text of the `"arguments"` value as `input_json_delta` events. If `arguments` comes before `name`, the whole call is buffered and emitted at `</tool_call>`. Invalid JSON at `</tool_call>` falls back to a text block containing the raw text.
4. **Hold-back window:** keeps the last 8 tokens' text unsent; each new window goes to `safety.ClassifyOutput`; a `block` verdict ends the stream with an `error` event (`type: "safety_error"`) and `stop_reason` is not reported.
5. **SSE writer:** frames events, writes with `await` (backpressure: a slow client stops the task from reading gRPC, the HTTP/2 window to the Inference Layer fills, the engine pauses the sequence), sends `ping` after 15 s of silence.

### 4.6 Local tiers

- **Auth cache:** `HashMap<key_sha256, (org, limits, expires)>`, TTL 60 s; negative entries 30 s. A revoked key may keep working for up to one TTL (documented trade-off).
- **Rate limit:** deny cache (`org → retry_at`) answers without a network call; a lease of up to 5% of each org limit, valid 1 s, is spent in memory before calling `Reserve`.

## 5. Backend services

### 5.1 ratelimit

- Keys `rl:{org}:rpm`, `rl:{org}:itpm`, `rl:{org}:otpm`, each a hash `{tokens, ts}`; capacity = the per-minute limit, refill rate = limit / 60 s.
- One Lua script checks and debits all three buckets **atomically**: if any bucket is short, nothing is debited and the reply is the longest wait in ms. Time comes from `redis.call('TIME')`.
- `Refund` adds back, capped at capacity. `Lease` debits like `Reserve` and returns the granted amounts with a 1 s TTL.
- Limits travel with each request (from auth), so ratelimit has no database.

### 5.2 auth

- `auth.orgs(id text PK, name text, rpm int, input_tpm int, output_tpm int)`.
- `auth.api_keys(hash bytea PK, org_id text FK, created_at timestamptz, revoked_at timestamptz NULL)`.
- Keys: `sk-plat-` + 32 random bytes in base62; only SHA-256 is stored (high-entropy secrets need no slow hash).
- CLI: `auth create-org`, `auth create-key --org <id>` (prints the key once), `auth revoke-key`.

### 5.3 safety

- `ClassifyInput(text)` → verdict. `ClassifyOutput` is a bidirectional stream: the client sends `OutputWindow{seq, text}`, the server answers `Verdict{seq, allowed, category}`.
- Fake classifier: configured keyword and regex lists.

### 5.4 billing

- `messages.usage_outbox(id bigserial PK, request_uuid uuid UNIQUE, org_id, model, input_tokens, cached_tokens, output_tokens, stop_reason, created_at, relayed_at NULL)`.
- `billing.ledger(request_uuid uuid PK, org_id, input_tokens, cached_tokens, output_tokens, amount_microusd bigint, created_at)`.
- Relay loop, one transaction per batch: `SELECT … WHERE relayed_at IS NULL ORDER BY id LIMIT 100 FOR UPDATE SKIP LOCKED` → `INSERT INTO billing.ledger … ON CONFLICT (request_uuid) DO NOTHING` → `UPDATE … SET relayed_at = now()`.
- Prices (micro-USD per token for input, cached input and output) come from config.
- `billing reconcile` compares token totals of relayed outbox rows with the ledger.

## 6. Internal gRPC contract (`api/proto/platform.proto`)

```proto
syntax = "proto3";
package platform;

message Empty {}
message Limits { uint32 rpm = 1; uint32 input_tpm = 2; uint32 output_tpm = 3; }
message Cost   { uint32 requests = 1; uint32 input_tokens = 2; uint32 output_tokens = 3; }

service Auth { rpc VerifyKey(VerifyKeyRequest) returns (VerifyKeyResponse); }
message VerifyKeyRequest  { bytes key_sha256 = 1; }
message VerifyKeyResponse { bool valid = 1; string org_id = 2; Limits limits = 3; }

service RateLimit {
  rpc Reserve(ReserveRequest) returns (ReserveResponse);
  rpc Refund(RefundRequest)   returns (Empty);
  rpc Lease(LeaseRequest)     returns (LeaseResponse);
}
message ReserveRequest  { string org_id = 1; Limits limits = 2; Cost cost = 3; }
message ReserveResponse { bool allowed = 1; uint32 retry_after_ms = 2; }
message RefundRequest   { string org_id = 1; Limits limits = 2; Cost cost = 3; }
message LeaseRequest    { string org_id = 1; Limits limits = 2; Cost want = 3; }
message LeaseResponse   { Cost granted = 1; uint32 ttl_ms = 2; }

service Safety {
  rpc ClassifyInput(ClassifyInputRequest) returns (Verdict);
  rpc ClassifyOutput(stream OutputWindow) returns (stream Verdict);
}
message ClassifyInputRequest { string request_id = 1; string text = 2; }
message OutputWindow { uint64 seq = 1; string text = 2; }
message Verdict      { uint64 seq = 1; bool allowed = 2; string category = 3; }
```

The client to the Inference Layer is generated from `inference/proto/inference.proto` (unchanged).

## 7. Failure handling

| Failure | Behaviour |
|---|---|
| Malformed JSON, unsupported field or block, `max_tokens` out of range | `400 invalid_request_error` |
| Unknown or revoked key | `401 authentication_error` |
| Quota exceeded | `429 rate_limit_error` + `retry-after` |
| Inference Layer `RESOURCE_EXHAUSTED` / `UNAVAILABLE` before streaming | `529 overloaded_error` |
| Inference Layer `INVALID_ARGUMENT` | `400 invalid_request_error` |
| Error mid-stream | `event: error`; usage for generated tokens is still recorded |
| auth down | Cached keys keep working; uncached keys get `503 api_error` |
| ratelimit down or slower than 5 ms | Fail open on the local lease and a per-node local limit; metric incremented |
| safety down | Input: fail closed (`503`); output: fail open, metric incremented |
| Postgres (outbox) down | The response is unaffected; usage waits in a bounded in-memory queue and is retried; on overflow it is logged and counted (reconciliation detects the gap) |
| Client disconnects | Cancellation propagates to the Inference Layer; quota refunded; outbox row written with the tokens generated |

Retries: only the client retries full requests. `messages` never retries the Inference Layer once a token has been sent.

## 8. Testing (target ≥ 80% line coverage)

| Level | Examples |
|---|---|
| Unit + property | Tokenizer matches every fixture; `decode(encode(s)) == s` (proptest); tool-call parser gives the same result for any chunking of the same text (proptest); UTF-8 buffer never emits invalid UTF-8; token bucket refill and refund with simulated time |
| Unit with fakes | `messages` against `FakeAuth`, `FakeRateLimit`, `FakeSafety`, `FakeInference` behind traits: HTTP status codes, SSE event order, non-streaming JSON, refund and outbox on cancel, stop sequences |
| gRPC integration | Each service on a real socket in tests |
| Real infrastructure | Lua on real Redis (atomic multi-bucket debit, deny debits nothing); relay on real Postgres (two concurrent relays, duplicates); run when `REDIS_URL` / `DATABASE_URL` are set, `scripts/test-infra.sh` starts Docker |
| Fault injection | ratelimit down → fail open; safety down → input blocked; Inference Layer overloaded → 529; client disconnect → refund + outbox |
| End to end | `scripts/up.sh` (Docker, Inference Layer with the fake model, five services); the official Anthropic Python SDK via `uv run --with anthropic`, streaming and non-streaming, including a tool call; one real-model smoke: a text question gets a text answer |

## 9. Risks

| Risk | Mitigation |
|---|---|
| Hand-written GPT-2 pre-tokeniser drifts from the reference | 200 committed fixtures cover the tricky classes; any mismatch fails the build |
| A 135M model calls tools poorly | Mechanism tested with `FakeInference` scripted outputs; real-model tool use is a demo only |
| Disk and RAM with many processes | Shared workspace `target/`, `debug = 0`; small Alpine images; `RAYON_NUM_THREADS` capped for the Inference Layer in `up.sh` |
| Tests depending on Docker are slow or unavailable | Fakes cover logic; infrastructure tests are opt-in via environment variables and a script |

## 10. Rough task breakdown (the plan will refine it)

1. Workspace, proto crate, common crate, docker compose, migrations runner
2. Tokenizer with fixtures
3. Chat template, UTF-8 buffer, stop sequences, tool-call parser
4. auth service + CLI
5. ratelimit service (Lua)
6. safety service (bidi stream)
7. messages: HTTP API, validation, non-streaming path with fakes
8. messages: streaming SSE, backpressure, cancellation, local tiers, real gRPC clients
9. billing: outbox writer in messages + relay + reconcile
10. End to end: `up.sh`, SDK tests, overhead benchmark, README (EN + VI), handbook chapter 9 status
