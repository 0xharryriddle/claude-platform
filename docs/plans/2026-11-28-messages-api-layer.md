# Messages API Layer Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build the Messages API Layer: five Rust services that expose an Anthropic-compatible `POST /v1/messages` in front of the Inference Layer, with auth, two-tier rate limiting, a safety hold-back, streaming and billing.

**Architecture:** A Cargo workspace `api/` with one crate per service (`messages`, `auth`, `ratelimit`, `safety`, `billing`) plus shared `proto` and `common` crates. `messages` (axum) owns the tokenizer, template and stream pipeline and calls the others over gRPC; billing reads a transactional outbox in Postgres. Redis and Postgres run via docker compose.

**Tech Stack:** Rust 2024, tokio 1.54, axum 0.8.9, tonic 0.14.9 + tonic-prost-build, prost 0.14.6, tokio-postgres 0.7.18, redis (tokio-comp, script), sha2 0.10.9, uuid 1.29 (v4), rand 0.9.5, serde/serde_json, clap 4.6 (derive, env), proptest 1.12 (dev), reqwest 0.13 (dev, stream).

**Spec:** `docs/specs/2026-11-28-messages-api-layer-design.md`

## Global Constraints

- All code lives under `api/`; run cargo commands from `api/`. Workspace `[profile.dev]` and `[profile.test]`: `debug = 0`, `incremental = false`.
- Ports: messages `127.0.0.1:8080` (HTTP), auth `8101`, ratelimit `8102`, safety `8103` (gRPC); Inference gateway `http://127.0.0.1:7000`.
- Every binary takes flags with env fallbacks (`clap` `env` feature): `DATABASE_URL` (default `postgres://platform:platform@127.0.0.1:5432/platform`), `REDIS_URL` (default `redis://127.0.0.1:6379`).
- Postgres schemas: `auth` (owned by auth), `messages` (owned by messages), `billing` (owned by billing). Each service runs its own migrations at startup through `common::db::migrate`.
- Defaults: model name `smollm2-135m-instruct`; `max_tokens` ≤ 4096; context limit 8192 tokens (`prompt + max_tokens`); auth cache TTL 60 s, negative TTL 30 s; lease = 5% of each limit, TTL 1 s; ratelimit call timeout 5 ms; hold-back window 8 tokens; ping after 15 s idle; outbox relay batch 100; in-memory usage queue bound 10 000.
- Tokenizer file: `--tokenizer` / `TOKENIZER_PATH`, default `../inference/models/smollm2-135m/tokenizer.json` (relative to `api/`). Tests that need it fail with the message `run inference/scripts/fetch-model.sh first` when it is missing.
- Infrastructure tests read `DATABASE_URL` / `REDIS_URL` through `common::testenv`; when unset they print `skipped: <VAR> not set` and return. `scripts/test-infra.sh` starts docker compose and runs `cargo test` with both set.
- Errors returned to clients carry only a safe message and the `request_id`.
- Commits: conventional commits, scope `api`, body names the layer/component/task in full words ("Messages API Layer — Task N: …"); no attribution trailer.
- Docs are English-first with `.vi.md` companions.

## Review Focus

1. An empty `messages` list, or one whose first message is from the assistant → `400` before any downstream call. Test: Task 7 `rejects_empty_or_assistant_first`.
2. Vietnamese and emoji text, in prompts and in streamed output split mid-character across tokens → exact text, never `U+FFFD`. Tests: Task 2 fixtures; Task 7 `streams_multibyte_text_exactly`.
3. Client disconnects before the first token (while the request is in rate limiting or tokenising) → the reservation is refunded and an outbox row with `output_tokens = 0` is written. Test: Task 8 `disconnect_before_first_token_refunds`.
4. A stop sequence split across two tokens → detected, text before it emitted, `stop_reason = stop_sequence`. Test: Task 3 `stop_sequence_across_pushes`.
5. `prompt + max_tokens` over the context limit → `400` and no quota reserved. Test: Task 7 `rejects_over_context_before_reserve`.

---

### Task 1: Workspace, contracts, shared infrastructure

**Files:**
- Create: `api/Cargo.toml` (workspace, members `crates/*`, shared `[workspace.dependencies]`, profiles), `api/proto/platform.proto` (verbatim from spec §6), `api/docker-compose.yml` (`redis:7-alpine` on 6379; `postgres:16-alpine` on 5432, user/password/db `platform`), `api/scripts/test-infra.sh`, `api/.gitignore` (`target/`)
- Create: `api/crates/proto/{Cargo.toml,build.rs,src/lib.rs}`, `api/crates/common/{Cargo.toml,src/lib.rs,src/db.rs,src/testenv.rs,src/shutdown.rs}`
- Modify: root `.gitignore` (add `api/target/`)

**Interfaces:**
- Produces:
  - `proto::platform::*` (messages, `auth_client/auth_server`, `rate_limit_client/rate_limit_server`, `safety_client/safety_server`) and `proto::inference::*` (client of `../inference/proto/inference.proto`; build with `build_server(false)` for it).
  - `common::db::connect(url: &str) -> anyhow::Result<tokio_postgres::Client>` (spawns the connection task).
  - `common::db::migrate(client: &tokio_postgres::Client, schema: &str, steps: &[&str]) -> anyhow::Result<()>`: creates the schema and `<schema>.migrations(version int PK)`, applies each step whose index is not recorded, one transaction per step.
  - `common::testenv::{database_url, redis_url}() -> Option<String>`; `common::testenv::fresh_schema(prefix: &str) -> String` (unique name for test isolation).
  - `common::shutdown::signal() -> impl Future<Output = ()>` (Ctrl-C / SIGTERM).

- [ ] **Step 1: Write failing tests** in `crates/proto/src/lib.rs` (`contracts_compile`: build a `platform::ReserveRequest` with nested `Limits`/`Cost` and a `inference::GenerateRequest`, assert field values) and `crates/common/src/db.rs` (`migrate_is_idempotent`: skip without `DATABASE_URL`; migrate a fresh schema with two steps creating a table and inserting a row, run `migrate` twice, assert the row count is 1 and `migrations` holds versions 0 and 1).
- [ ] **Step 2: Run** `cargo test --workspace` → FAIL (crates missing).
- [ ] **Step 3: Implement** the workspace, both build scripts (`tonic_prost_build`, `protoc-bin-vendored` as in `inference/build.rs`), `common`.
- [ ] **Step 4: Run** `cargo test --workspace` → PASS (migration test prints skipped); then `./scripts/test-infra.sh` → PASS with `migrate_is_idempotent` actually run.
- [ ] **Step 5: Commit** `feat(api): scaffold Messages API workspace with contracts and shared infrastructure`.

### Task 2: Byte-level BPE tokenizer

**Files:**
- Create: `api/crates/messages/{Cargo.toml,src/lib.rs,src/main.rs}` (main prints usage only for now), `api/crates/messages/src/tokenizer/{mod.rs,bytes.rs,pretok.rs,bpe.rs}`
- Create: `api/scripts/gen-tokenizer-fixtures.py`, `api/crates/messages/tests/fixtures/tokenizer.jsonl` (generated, committed), `api/crates/messages/tests/tokenizer.rs`

**Interfaces:**
- Produces: `messages::tokenizer::Tokenizer` with
  - `from_file(path: &Path) -> anyhow::Result<Tokenizer>`
  - `encode(&self, text: &str) -> Vec<u32>` (special tokens such as `<|im_start|>` map to their ids)
  - `token_bytes(&self, id: u32) -> &[u8]` (raw bytes; special tokens give their literal text)
  - `decode(&self, ids: &[u32]) -> String` (lossy, for tests and non-streaming)
  - `special_id(&self, token: &str) -> Option<u32>`; `eos_id(&self) -> u32` (`<|im_end|>`)
- Pre-tokeniser = `Digits{individual_digits: true}` then GPT-2 ByteLevel pattern `'s|'t|'re|'ve|'m|'ll|'d| ?\p{L}+| ?\p{N}+| ?[^\s\p{L}\p{N}]+|\s+(?!\S)|\s+`, hand-written as a scanner over `char` classes.

- [ ] **Step 1: Write the fixture generator** (`uv run --with tokenizers python api/scripts/gen-tokenizer-fixtures.py <tokenizer.json> > …/tokenizer.jsonl`) over ~200 strings: English sentences, Vietnamese with diacritics, emoji (incl. ZWJ sequences), code (Rust, Python, JSON), numbers and digit runs, tabs/newlines and runs of spaces before words and at end of text, contractions, ChatML strings with special tokens, empty string. Each line `{"text": …, "ids": […]}`. Run it and commit the output.
- [ ] **Step 2: Write failing tests** in `tests/tokenizer.rs`: `matches_hf_fixtures` (every line: `encode(text) == ids`, failure message prints the text and first differing index); `special_tokens_are_atomic` (`encode("<|im_start|>user")` starts with the `<|im_start|>` id); `token_bytes_concat_is_text` (for each fixture, concatenating `token_bytes` equals `text.as_bytes()`); proptest `decode_encode_round_trip` (any `String` up to 64 chars: `decode(encode(s)) == s`).
- [ ] **Step 3: Run** `cargo test -p messages --test tokenizer` → FAIL.
- [ ] **Step 4: Implement** `bytes.rs` (GPT-2 byte↔unicode table), `pretok.rs` (scanner), `bpe.rs` (merge by rank on a `Vec` of symbols; `HashMap<(u32,u32), u32>` rank table; per-word cache `Mutex<HashMap<String, Vec<u32>>>` capped at 50 000 entries, cleared when full), `mod.rs` (special-token split, then pre-tokenise, then BPE).
- [ ] **Step 5: Run** the tests → PASS. **Step 6: Commit** `feat(api): add byte-level BPE tokenizer verified against Hugging Face fixtures`.

### Task 3: API types, chat template, stream stages

**Files:**
- Create: `api/crates/messages/src/types.rs`, `src/template.rs`, `src/stream/{mod.rs,utf8.rs,stop.rs,toolcall.rs}`

**Interfaces:**
- Produces:
  - `types::MessagesRequest { model, max_tokens: u32, messages: Vec<Message>, system: Option<System>, tools: Vec<Tool>, tool_choice: Option<ToolChoice>, stop_sequences: Vec<String>, temperature: Option<f32>, stream: bool, metadata: Option<Value> }` with serde `deny_unknown_fields` off, `Message { role: Role, content: Content }`, `Content::{Text(String), Blocks(Vec<Block>)}`, `Block::{Text{text}, ToolUse{id,name,input: Value}, ToolResult{tool_use_id, content: ToolResultContent, is_error: Option<bool>}}`, `Tool { name, description: Option<String>, input_schema: Value }`, `ToolChoice::{Auto, None}`; response types `MessageResponse`, `ResponseBlock`, `Usage { input_tokens, output_tokens, cache_read_input_tokens }`, `StopReason::{EndTurn, MaxTokens, StopSequence, ToolUse}` serialised in snake case.
  - `template::render(req: &MessagesRequest) -> String` (ChatML per spec §4.4, ends with `<|im_start|>assistant\n`).
  - `stream::utf8::Utf8Buffer { push(&mut self, bytes: &[u8]) -> String, finish(self) -> String }`
  - `stream::stop::StopMatcher { new(stops: Vec<String>), push(&mut self, text: &str) -> StopOut, finish(self) -> String }` with `StopOut { emit: String, matched: Option<String> }`
  - `stream::toolcall::ToolCallParser { new(enabled: bool), push(&mut self, text: &str) -> Vec<Piece>, finish(self) -> Vec<Piece> }` with `Piece::{Text(String), ToolStart{id: String, name: String}, ToolArgs(String), ToolEnd}`; ids `toolu_` + 24 base62 chars.

- [ ] **Step 1: Write failing tests**:
  - types: `parses_sdk_style_request` (string content, block content, system as blocks, tools) and `serialises_message_response` (exact JSON field names `type: "message"`, `stop_reason: "tool_use"`).
  - template: `renders_chatml` (system + user → exact string), `renders_tools_and_results` (tool section present; `tool_use` → `<tool_call>{"name":…,"arguments":…}</tool_call>`; `tool_result` → `<tool_response>…</tool_response>`), `tool_choice_none_omits_tools`.
  - utf8: `splits_multibyte_char` (`"ệ"` bytes pushed one at a time emit `""`, `""`, `"ệ"`), proptest `any_chunking_reassembles` (random split points of a UTF-8 string: concatenated output == input, each emitted string valid).
  - stop: `stop_sequence_across_pushes` (stops `["END"]`; push `"abcE"`, `"ND tail"` → emitted text `"abc"`, matched `Some("END")`), `holds_back_only_needed_chars` (stops `["XYZ"]`, push `"hello"` emits `"hel"`), `no_stops_passes_through`.
  - toolcall: `plain_text_passes` , `parses_tool_call` (`"Hi <tool_call>{\"name\": \"get_weather\", \"arguments\": {\"city\": \"Paris\"}}</tool_call>"` → `Text("Hi ")`, `ToolStart{name:"get_weather"}`, concatenated `ToolArgs` parse to `{"city":"Paris"}`, `ToolEnd`), `invalid_json_falls_back_to_text`, `arguments_before_name_buffers`, `partial_tag_at_end_is_text` (`"a <tool_ca"` then `finish()` → text `"a <tool_ca"`), proptest `chunking_invariant` (same input split randomly yields the same concatenated text and the same tool calls), `disabled_parser_is_text`.
- [ ] **Step 2: Run** `cargo test -p messages --lib` → FAIL. **Step 3: Implement.** **Step 4: Run** → PASS.
- [ ] **Step 5: Commit** `feat(api): add Messages API types, ChatML template and streaming text stages`.

### Task 4: auth service

**Files:**
- Create: `api/crates/auth/{Cargo.toml,src/lib.rs,src/store.rs,src/keys.rs,src/service.rs,src/main.rs}`, `api/crates/auth/tests/auth.rs`

**Interfaces:**
- Consumes: `common::db`, `proto::platform`.
- Produces:
  - `auth::keys::{generate() -> String, hash(key: &str) -> [u8; 32]}` (format `sk-plat-` + 43 base62 chars from 32 random bytes).
  - `auth::store::AuthStore::new(client, schema: &str)`, `migrate()`, `create_org(id, name, limits: Limits)`, `create_key(org_id) -> String`, `revoke(key: &str) -> bool`, `verify(hash: &[u8; 32]) -> Option<(String, Limits)>` (none if unknown or revoked).
  - `auth::service::AuthService` implementing `platform::auth_server::Auth`; `VerifyKey` with a hash not 32 bytes → `INVALID_ARGUMENT`.
  - Binary: `auth serve --listen 127.0.0.1:8101`, `auth create-org --id --name --rpm --input-tpm --output-tpm`, `auth create-key --org`, `auth revoke-key --key`.
- [ ] **Step 1: Write failing tests**: unit `key_format_and_hash` (prefix, length, two keys differ, hash stable); integration (skip without `DATABASE_URL`, fresh schema each): `verify_known_key`, `unknown_and_revoked_keys_fail`, `grpc_verify_round_trip` (serve on port 0, call through `AuthClient`), `grpc_rejects_bad_hash_length`.
- [ ] **Step 2: Run** `./scripts/test-infra.sh -p auth` → FAIL. **Step 3: Implement.** **Step 4: Run** → PASS.
- [ ] **Step 5: Commit** `feat(api): add auth service with hashed API keys`.

### Task 5: ratelimit service

**Files:**
- Create: `api/crates/ratelimit/{Cargo.toml,src/lib.rs,src/bucket.rs,src/redis_limiter.rs,src/service.rs,src/main.rs,src/reserve.lua}`, `api/crates/ratelimit/tests/redis.rs`

**Interfaces:**
- Produces:
  - `ratelimit::bucket::{BucketState { tokens: f64, ts_ms: u64 }, refill(state, capacity: f64, now_ms: u64) -> BucketState, check(states: [BucketState; 3], caps: [f64; 3], need: [f64; 3], now_ms) -> Result<[BucketState; 3], u64 /*retry_after_ms*/>}`: the pure model of the Lua script (rate = capacity / 60 000 per ms).
  - `ratelimit::redis_limiter::Limiter::new(redis_url, key_prefix: &str)`, `reserve(org, limits, cost) -> Decision { allowed: bool, retry_after_ms: u32 }`, `refund(org, limits, cost)`, `lease(org, limits, want: Cost) -> Cost`.
  - `ratelimit::service::RateLimitService` implementing `platform::rate_limit_server::RateLimit`; lease TTL reported as 1000 ms.
  - Binary: `ratelimit serve --listen 127.0.0.1:8102`.
- `reserve.lua` mirrors `bucket::check` over keys `{prefix}{org}:rpm|itpm|otpm`, time from `redis.call('TIME')`, `PEXPIRE` 120 000; refund is the same script with negative need, capped at capacity.
- [ ] **Step 1: Write failing tests**: unit `refills_linearly`, `denies_without_debiting_any_bucket` (one short bucket → all three unchanged, retry = wait of the slowest), `refund_caps_at_capacity`; integration (skip without `REDIS_URL`, unique prefix): `lua_matches_model` (sequence of reserves/refunds gives the same allow/deny pattern as `bucket::check` under the same limits), `atomic_under_concurrency` (100 concurrent reserves of cost 1 against rpm 10 → exactly 10 allowed), `lease_grants_at_most_requested`, `grpc_round_trip`.
- [ ] **Step 2: Run** → FAIL. **Step 3: Implement.** **Step 4: Run** `./scripts/test-infra.sh -p ratelimit` → PASS.
- [ ] **Step 5: Commit** `feat(api): add ratelimit service with atomic multi-bucket Lua script`.

### Task 6: safety service

**Files:**
- Create: `api/crates/safety/{Cargo.toml,src/lib.rs,src/classifier.rs,src/service.rs,src/main.rs}`, `api/crates/safety/tests/safety.rs`

**Interfaces:**
- Produces:
  - `safety::classifier::Classifier::new(words: Vec<String>, patterns: Vec<String>) -> anyhow::Result<Classifier>`, `classify(&self, text: &str) -> Option<String /*category*/>` (case-insensitive words; `regex` crate for patterns).
  - `safety::service::SafetyService` implementing `platform::safety_server::Safety`: `ClassifyOutput` answers every `OutputWindow` with a `Verdict` carrying the same `seq`.
  - Binary: `safety serve --listen 127.0.0.1:8103 --block-word <w>… --block-pattern <re>…` (defaults: words `["forbidden-demo-word"]`).
- [ ] **Step 1: Write failing tests**: unit `blocks_words_case_insensitively`, `blocks_patterns`, `allows_clean_text`; integration (in-process server on port 0): `classify_input_unary`, `bidi_verdicts_keep_seq_order` (send seq 1..=5 with the 4th blocked → five verdicts, seq preserved, only 4 blocked), `client_close_ends_server_stream`.
- [ ] **Step 2: Run** `cargo test -p safety` → FAIL. **Step 3: Implement.** **Step 4: Run** → PASS.
- [ ] **Step 5: Commit** `feat(api): add safety service with bidirectional output classification`.

### Task 7: messages — HTTP API and pipeline with fakes

**Files:**
- Create: `api/crates/messages/src/{deps.rs,error.rs,app.rs,pipeline.rs,fakes.rs}`, `api/crates/messages/tests/http.rs`

**Interfaces:**
- Consumes: Tasks 2–3.
- Produces:
  - `deps.rs` (all `#[tonic::async_trait]`, `Send + Sync`); `Limits` and `Cost` are the generated `proto::platform` types; `messages` never depends on the `auth`/`ratelimit`/`safety` crates:
    - `OrgInfo { org_id: String, limits: Limits }`; `Decision { allowed: bool, retry_after_ms: u32 }`; `DepError::{Unavailable, Rejected(String)}`
    - `trait AuthClient { async fn verify(&self, key_hash: [u8; 32]) -> Result<Option<OrgInfo>, DepError>; }`
    - `trait RateLimitClient { async fn reserve(&self, org: &OrgInfo, cost: Cost) -> Result<Decision, DepError>; async fn refund(&self, org: &OrgInfo, cost: Cost); async fn lease(&self, org: &OrgInfo, want: Cost) -> Result<Cost, DepError>; }`
    - `trait SafetyClient { async fn classify_input(&self, text: &str) -> Result<Option<String>, DepError>; async fn open_output(&self) -> Result<Box<dyn OutputGuard>, DepError>; }`, `trait OutputGuard: Send { async fn check(&mut self, window: &str) -> Result<bool /*allowed*/, DepError>; }`
    - `trait InferenceClient { async fn generate(&self, req: InferRequest) -> Result<BoxStream<'static, Result<InferEvent, DepError>>, DepError>; }` with `InferRequest { request_id, token_ids, max_tokens, temperature }`, `InferEvent::{Token(u32), Finish { reason: FinishKind, prompt_tokens, cached_tokens, output_tokens }}`; `DepError::Rejected` carries the gRPC code name for mapping.
    - `trait UsageSink { fn record(&self, usage: UsageRecord); }` (non-blocking) with `UsageRecord { request_uuid: Uuid, org_id, model, input_tokens, cached_tokens, output_tokens, stop_reason: String }`
  - `error::ApiError { status: StatusCode, kind: &'static str, message: String }` + `IntoResponse` (body per spec §4.2); constructors `invalid`, `auth`, `rate_limited(retry_after_ms)`, `overloaded`, `unavailable`, `internal`.
  - `pipeline::ApiEvent` (one variant per SSE event of spec §4.2) and `pipeline::run(ctx: PipelineCtx, upstream) -> impl Stream<Item = ApiEvent>`: token bytes → `Utf8Buffer` → `StopMatcher` → `ToolCallParser` → hold-back (Task 8 adds safety; here pass-through) → events; stop on stop sequence drops `upstream`.
  - `app::AppState { tokenizer: Arc<Tokenizer>, auth, ratelimit, safety, inference: Arc<dyn …>, usage: Arc<dyn UsageSink>, cfg: AppConfig }`, `app::router(state) -> axum::Router` with `POST /v1/messages` (non-streaming path: fold `ApiEvent`s into `MessageResponse`).
  - `fakes.rs` (`#[cfg(any(test, feature = "fakes"))]`): `FakeAuth`, `FakeRateLimit` (records calls), `FakeSafety`, `FakeInference` (scripted token ids or a text it tokenises; optional delay), `MemoryUsage`.
- Validation order (spec §4.1): JSON + fields → `400`; auth → `401`; template + tokenise and `classify_input` in `tokio::join!`; context check (`prompt + max_tokens > 8192` → `400`) **before** reserve; reserve → `429` with `retry-after = ceil(ms/1000)`.
- Inference error mapping: `RESOURCE_EXHAUSTED`/`UNAVAILABLE` → `529 overloaded_error`; `INVALID_ARGUMENT` → `400`.
- [ ] **Step 1: Write failing tests** in `tests/http.rs` (router driven with `tower::ServiceExt::oneshot`): `non_stream_returns_message` (fake inference emits text "Paris." → `content[0].text == "Paris."`, `stop_reason == "end_turn"`, usage counts), `missing_key_401`, `bad_json_400`, `rejects_empty_or_assistant_first`, `rejects_unknown_model`, `rejects_over_context_before_reserve` (FakeRateLimit saw no reserve), `rate_limited_429_with_retry_after`, `input_blocked_400`, `safety_down_blocks_input_503` (FakeSafety returns `Unavailable` → `503 api_error`, no reserve), `inference_overloaded_529`, `tool_call_becomes_tool_use_block` (scripted `<tool_call>` output → `content[1].type == "tool_use"`, `input == {"city":"Paris"}`, `stop_reason == "tool_use"`), `stop_sequence_stops_generation`, `streams_multibyte_text_exactly` (scripted tokens of `"Xin chào 👋"` → exact text), `usage_recorded_once` (MemoryUsage has one record with matching counts), `refund_after_short_answer` (refund cost = `max_tokens − output_tokens`).
- [ ] **Step 2: Run** `cargo test -p messages --test http` → FAIL. **Step 3: Implement.** **Step 4: Run** → PASS.
- [ ] **Step 5: Commit** `feat(api): add Messages API HTTP endpoint and response pipeline`.

### Task 8: messages — streaming, local tiers, real clients

**Files:**
- Create: `api/crates/messages/src/{sse.rs,local.rs,clients.rs}`; Modify: `app.rs`, `pipeline.rs` (safety hold-back), `main.rs` (serve); Test: `api/crates/messages/tests/stream.rs`, `api/crates/messages/tests/clients.rs`

**Interfaces:**
- Produces:
  - `sse::to_sse(events) -> axum::response::Sse<…>` with `KeepAlive` replaced by a manual 15 s `ping` event (configurable for tests).
  - Pipeline hold-back: keeps the last 8 tokens' text; each time the window advances, `OutputGuard::check(window_text)`; blocked → `ApiEvent::Error { kind: "safety_error" }` and stop; guard errors → allow (fail open) and count.
  - `local::AuthCache { new(ttl, negative_ttl), get, put }`, `local::Quota { deny_until(org) -> Option<Instant>, set_deny, try_spend(org, cost) -> bool, add_lease(org, granted, ttl) }`; wired so that `reserve` is skipped when the lease covers the cost and the network call has a 5 ms timeout (timeout or `Unavailable` → allow, counted as fail-open).
  - `clients::{GrpcAuth, GrpcRateLimit, GrpcSafety, GrpcInference}` implementing the `deps` traits over tonic channels (`connect_lazy`).
  - Binary: `messages serve --listen 127.0.0.1:8080 --auth … --ratelimit … --safety … --inference … --tokenizer …`.
  - Every finished request (end, stop, error, client disconnect) records usage and refunds exactly once (a drop guard owns both).
- [ ] **Step 1: Write failing tests** in `tests/stream.rs` (real HTTP on port 0 with `reqwest`, fakes): `sse_event_order` (exact sequence `message_start, content_block_start, ping?, content_block_delta+, content_block_stop, message_delta, message_stop`), `sse_tool_use_events` (`input_json_delta` chunks join to the arguments JSON), `ping_when_idle` (fake inference delays 300 ms with ping interval 100 ms → at least one `ping`), `client_disconnect_cancels_upstream` (read one delta, drop the response → fake inference observes its stream dropped within 1 s; usage recorded once; refund recorded), `disconnect_before_first_token_refunds`, `safety_blocks_mid_stream` (blocked window → `error` event with `safety_error`, no `message_stop`), `safety_down_fails_open_on_output`, `auth_cache_avoids_second_call`, `negative_cache_for_bad_key`, `auth_down_serves_cached_keys` (after one success, FakeAuth goes `Unavailable`: the cached key still gets 200, a new key gets `503`), `deny_cache_skips_ratelimit` (after a 429, a second request within retry-after gets 429 without a ratelimit call), `lease_skips_reserve`, `ratelimit_timeout_fails_open`. In `tests/clients.rs`: `grpc_clients_against_real_services` (spawn auth/ratelimit/safety in-process; skip without infra env).
- [ ] **Step 2: Run** → FAIL. **Step 3: Implement.** **Step 4: Run** `cargo test -p messages` and `./scripts/test-infra.sh -p messages` → PASS.
- [ ] **Step 5: Commit** `feat(api): stream Messages API responses with backpressure, cancellation and local tiers`.

### Task 9: billing — outbox and relay

**Files:**
- Create: `api/crates/messages/src/usage.rs` (Postgres sink), `api/crates/billing/{Cargo.toml,src/lib.rs,src/relay.rs,src/reconcile.rs,src/main.rs}`, `api/crates/billing/tests/billing.rs`; Modify: `messages/src/main.rs` (wire the sink, run `messages` migrations)

**Interfaces:**
- Produces:
  - `messages::usage::PgUsageSink::start(client, capacity: usize) -> PgUsageSink` implementing `UsageSink`: bounded `mpsc` (10 000), writer task inserting into `messages.usage_outbox` with `ON CONFLICT (request_uuid) DO NOTHING`, retrying with backoff on errors; full queue → log + counter.
  - `messages::usage::MIGRATIONS: &[&str]` (outbox table per spec §5.4).
  - `billing::relay::relay_once(client: &mut Client, prices: Prices, batch: i64) -> anyhow::Result<usize>`, `Prices { input, cached, output }` in micro-USD per token; `amount = input·(input_tokens − cached) + cached·cached_tokens + output·output_tokens`.
  - `billing::reconcile::reconcile(client) -> Report { outbox_tokens: [i64; 3], ledger_tokens: [i64; 3], missing: i64 }`.
  - Binary: `billing relay --interval-ms 500 --price-input … --price-cached … --price-output …`, `billing reconcile`.
- [ ] **Step 1: Write failing tests** (skip without `DATABASE_URL`, fresh schemas): `sink_writes_outbox`, `sink_is_idempotent_on_uuid`, `relay_moves_rows_and_prices_them`, `concurrent_relays_never_double_bill` (two `relay_once` loops over 500 rows in parallel → ledger 500 rows, every outbox row relayed), `replayed_row_is_ignored` (reset `relayed_at` on one row, relay again → ledger unchanged), `reconcile_reports_gap` (delete one ledger row → `missing == 1`).
- [ ] **Step 2: Run** `./scripts/test-infra.sh -p billing -p messages` → FAIL. **Step 3: Implement.** **Step 4: Run** → PASS.
- [ ] **Step 5: Commit** `feat(api): add billing outbox relay with idempotent ledger and reconciliation`.

### Task 10: End to end, benchmark, documentation

**Files:**
- Create: `api/scripts/up.sh`, `api/scripts/e2e_sdk.py`, `api/crates/messages/src/bin/overhead.rs`, `api/README.md`, `api/README.vi.md`
- Modify: root `README.md` / `README.vi.md` (roadmap status), `docs/architecture-guide.html` and `.vi.html` chapter 9 (build status per component)

**Interfaces:**
- `up.sh [--real-model]`: `docker compose up -d --wait`; starts the Inference Layer (`../inference/scripts/up.sh`, fake model unless `--real-model`, `RAYON_NUM_THREADS=4`); starts auth, ratelimit, safety, billing relay, messages; seeds org `demo` (rpm 60, input_tpm 100 000, output_tpm 20 000) and prints one API key; Ctrl-C stops everything.
- `e2e_sdk.py` (run with `uv run --with anthropic`): reads `PLATFORM_API_KEY`, uses `anthropic.Anthropic(base_url="http://127.0.0.1:8080", api_key=…)`; checks non-streaming `messages.create`, streaming `messages.stream` (text accumulates, `get_final_message()` works), a tool definition round trip (parse only; with the fake model a tool call is not expected), a 429 after exhausting a tiny quota org; exits non-zero on failure.
- `overhead` binary: drives the router in-process with fakes (zero-latency inference) for 2 000 requests; prints p50/p99 of "request received → `InferenceClient::generate` called" and appends JSON to `bench-results.jsonl`.
- [ ] **Step 1:** Run `./scripts/up.sh` and `uv run --with anthropic python scripts/e2e_sdk.py` → all checks pass with the fake model.
- [ ] **Step 2:** Run `./scripts/up.sh --real-model` and the README's `curl` example asking "What is the capital of France?" → streamed text answer (record the output in the README).
- [ ] **Step 3:** Run `cargo run --release -p messages --bin overhead` → table printed; record numbers in the README.
- [ ] **Step 4:** Coverage: `./scripts/test-infra.sh` with `cargo llvm-cov --workspace --summary-only` → report the line percentage (target ≥ 80%).
- [ ] **Step 5:** Write the READMEs (EN + VI) and update handbook chapter 9 and root roadmaps.
- [ ] **Step 6: Commit** `feat(api): add end-to-end launch, SDK checks, overhead benchmark and docs`.
