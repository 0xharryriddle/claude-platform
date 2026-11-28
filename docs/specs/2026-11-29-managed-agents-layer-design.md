# Managed Agents Layer — Design Spec

- **Date:** 2026-11-29
- **Status:** Design approved in conversation; written spec awaiting review
- **Scope:** Third sub-project of *Build Claude Platform from scratch*: long-running, crash-tolerant agents that call the model through the Messages API Layer, run code in a sandbox that holds no secrets, and reach the outside world only through an egress proxy that injects credentials.
- **Handbook:** chapter 10 (mechanisms), chapters 4–6 (communication), chapter 16 (security model)
- **Prior art reviewed:** MLflow's agent server and AI Gateway. Adopted from it: OpenTelemetry tracing with typed spans, and connect-time SSRF protection at the egress point. Not adopted: MLflow wraps an agent function as an HTTP endpoint but has no durable event log, leases, sandbox or egress control, which are the subject of this layer.

## 1. Goals

**Success criteria**

1. A demo session runs end to end: the agent writes and runs a Python script in its sandbox, then creates an issue on `fakeapi`. `fakeapi` ends up with exactly one issue, created with a token the sandbox never saw.
2. Killing and restarting `agentd` in the middle of a turn: the session finishes and no external side effect is repeated.
3. Every security negative case (§9) is blocked and audited.
4. Jaeger shows one turn as a tree `AGENT → CHAT_MODEL / TOOL → HTTP`.
5. The layer runs against the real Messages API Layer (SmolLM2): the agent answers in text, showing the two layers connected.
6. English README with a Vietnamese companion; handbook chapter 10 marked with build status.

**Non-goals**

- MicroVM isolation (Firecracker). The sandbox is a Docker container behind a `Sandbox` interface so a microVM driver can replace it later.
- Real third-party integrations and real secrets (the external API is `fakeapi`). Real model quality: tests and demos use `scripted-model`; real Claude is not wired in.
- SPIFFE/SPIRE and mTLS between services: a short-lived HMAC sandbox token stands in for workload identity.
- Multi-region, autoscaling, quotas on agent compute.

## 2. Decisions taken during design

| Question | Decision |
|---|---|
| Sandbox | Docker container per session on an internal-only network, behind a `Sandbox` interface |
| Tools | `bash`, `read_file`, `write_file` (sandbox) and `http_request` (through the egress proxy, with credential injection) |
| Infrastructure | Postgres (shared instance, own schemas), a hand-written vault service (AES-256-GCM), OpenTelemetry traces to Jaeger |
| Model | Always the Messages API protocol: `scripted-model` (deterministic, speaks the protocol) for tests and demos; the real Messages API Layer as an option |
| Process layout | Go workspace `agents/` with services split along trust boundaries: `agentd`, `egress`, `vault`, `fakeapi`, `scripted-model` |

## 3. Architecture

```
client ─HTTP/SSE─▶ agentd :8200 ──HTTP (Messages API)──▶ messages :8080 | scripted-model :8090
                     │  (API + worker pool, several instances)
                     ├─SQL──▶ Postgres schema agents (sessions, events, leases)
                     ├─Docker API──▶ sandbox container per session (network sandbox-net)
                     └─OTLP──▶ Jaeger :4317 (UI :16686)
sandbox ──HTTPS via proxy (internal CA)──▶ egress :8300 ──▶ fakeapi :8310 (or the Internet)
                                             └─HTTP──▶ vault :8320 (egress only)
```

| Component | Responsibility | Trust |
|---|---|---|
| `agentd` | REST/SSE API, worker pool running the agent loop, sandbox lifecycle, event log | Never reads secrets (write-only `PUT`) |
| `egress` | TLS-terminating forward proxy: sandbox token check, allowlist, connect-time SSRF guard, credential injection, audit | The only component that reads secrets |
| `vault` | Encrypted secret store; `PUT` from agentd, `GET` only with the egress token | Holds the master key |
| `fakeapi` | Small GitHub-like API that requires a bearer token and honours `Idempotency-Key` | Stands in for an external service |
| `scripted-model` | Messages API–compatible server that replays a script of responses (text and `tool_use`) | Test/demo only |
| sandbox | Runs tool commands; has a session token and nothing else | Untrusted |

### 3.1 Layout

```
agents/
  go.work                      # workspace: one module per service + shared
  docker-compose.yml           # postgres:16-alpine, jaeger all-in-one, network sandbox-net (internal)
  sandbox/Dockerfile           # alpine + bash, curl, python3; non-root user
  scripts/{up.sh,test-infra.sh,gen-ca.sh}
  shared/   # config, db + migrations, OTel setup, sandbox token, HTTP helpers, test env
  agentd/  egress/  vault/  fakeapi/  scriptedmodel/
```

Go 1.25, standard library first (`net/http`, `crypto/tls`, `crypto/aes`, `crypto/cipher`, `crypto/hmac`, `log/slog`). Dependencies: `jackc/pgx/v5` (Postgres, `LISTEN/NOTIFY`), `docker/docker` client, `go.opentelemetry.io/otel` + OTLP gRPC exporter, `google.golang.org/grpc` + `protobuf` for the auth client (Go code generated from `api/proto/platform.proto` into `shared/platformpb`, committed, regenerated by `scripts/gen-proto.sh`). Ports and URLs are flags with environment fallbacks.

## 4. API (`agentd`)

Authentication: the same API keys as the Messages API Layer, checked through its `auth` service (`VerifyKey` over gRPC, results cached 60 s like the Messages API's local tier); sessions belong to an org. Without the Messages API Layer running (tests, `scripted-model` demos), `--dev-keys key=org,...` replaces the auth call. Errors use the Anthropic error envelope (`{"type":"error","error":{"type","message"}}`).

| Endpoint | Behaviour |
|---|---|
| `POST /v1/sessions` | Body `{system, tools: ["bash","read_file","write_file","http_request"], integrations: ["fakeapi"], allow: ["POST fakeapi.local/repos/*/issues", …]}` → `201 {id, status: "idle"}` |
| `POST /v1/sessions/{id}/messages` | Body `{content: "…"}` → `202`; appends `USER_MESSAGE`; the turn runs asynchronously. `409` while a turn is running |
| `GET /v1/sessions/{id}/events` | SSE; each event `id: <seq>`, `event: <type>`, `data: <json>`; replays from `Last-Event-ID + 1` then follows live; `ping` every 15 s |
| `GET /v1/sessions/{id}` | `{id, status: idle|running|failed|cancelled, last_seq}` |
| `POST /v1/sessions/{id}/cancel` | Appends `CANCELLED`, kills the running command, destroys the container, releases the lease |
| `PUT /v1/integrations/{name}` | Body `{token}`; forwards to vault for the caller's org; `204`; never readable back |

## 5. Agent loop, event log and recovery

### 5.1 Schema (`agents`)

```sql
sessions(id uuid PK, org_id text, config jsonb, status text, created_at timestamptz)
events(session_id uuid, seq bigint, type text, payload jsonb, epoch bigint, created_at timestamptz,
       PRIMARY KEY (session_id, seq))
leases(session_id uuid PK, owner text, epoch bigint, expires_at timestamptz)
audit(id bigserial, session_id uuid, method text, host text, path text, status int, bytes bigint,
      duration_ms int, decision text, created_at timestamptz)          -- written by egress
```

Event types: `USER_MESSAGE`, `MODEL_REQUESTED`, `MODEL_RESPONDED` (text + `tool_use` blocks + usage), `TOOL_INTENT` (`{tool_use_id, name, input, idempotency_key}`), `TOOL_RESULT` (`{tool_use_id, output, is_error}`), `ASSISTANT_DONE`, `CANCELLED`, `FAILED` (`{reason}`).

**Conditional append** — one statement; succeeds only for the next `seq` and the current lease epoch:

```sql
INSERT INTO agents.events (session_id, seq, type, payload, epoch)
SELECT $1, $2, $3, $4, $5
WHERE $2 = (SELECT coalesce(max(seq), 0) + 1 FROM agents.events WHERE session_id = $1)
  AND $5 = (SELECT epoch FROM agents.leases WHERE session_id = $1)
```

Zero rows inserted → the worker lost its lease (fencing) and stops. The primary key backs up the `seq` check under concurrency. Each append also `NOTIFY agents_events, '<session_id>:<seq>'`.

### 5.2 Leases and workers

- A session needs a worker when its last event is `USER_MESSAGE` or the turn is unfinished, and it has no live lease.
- Claim: `UPDATE agents.leases SET owner=$me, epoch=epoch+1, expires_at=now()+'10s' WHERE session_id=$1 AND expires_at < now() RETURNING epoch` (insert on first claim). Renew every 3 s while running; release on `ASSISTANT_DONE` / `FAILED` / `CANCELLED`.
- Each `agentd` instance runs a worker pool (default 4), discovering work through `LISTEN agents_work` plus a 2 s poll.

### 5.3 Loop

1. Rebuild the conversation from the log. Append `MODEL_REQUESTED`; call the Messages API (`/v1/messages`, non-streaming) with the session's system prompt and tool definitions; append `MODEL_RESPONDED`.
2. For each `tool_use`: append `TOOL_INTENT` with `idempotency_key = "<session_id>:<seq>"`; run the tool; append `TOOL_RESULT` (errors and timeouts are results the model reads).
3. If the response had `tool_use`, go to 1; otherwise append `ASSISTANT_DONE` and release the lease.
4. Limits: 25 model calls per turn, 120 s per tool, 15 min per turn → `FAILED` with the limit named. Messages API errors (529, network) are retried with jittered backoff up to 5 times, then `FAILED`.

### 5.4 Recovery

A new worker claims the expired lease with `epoch + 1` and replays the log:

| Last event | Action |
|---|---|
| `USER_MESSAGE`, `TOOL_RESULT` | Continue normally (call the model) |
| `MODEL_REQUESTED` | Call the model again (no external side effect) |
| `MODEL_RESPONDED` with pending `tool_use` | Run the tools not yet intended |
| `TOOL_INTENT` without `TOOL_RESULT` | `http_request`: run again with the same `Idempotency-Key` (the external API deduplicates). `bash` / `read_file` / `write_file`: do not re-run; record a `TOOL_RESULT` with `is_error: true` saying "the previous worker stopped while this command ran; it may or may not have completed" and let the model decide |

The session's container is reused if it is still alive (found by label `session_id`); otherwise a new one is created and the next tool result says the workspace was lost.

### 5.5 Event stream

`GET /events` reads events after `Last-Event-ID` from Postgres, then streams new ones as `NOTIFY` arrives. The agent never depends on a connected client.

### 5.6 Tracing

One trace per turn; spans typed after MLflow's `SpanType`: `AGENT` (the loop), `CHAT_MODEL` (each model call, with input/output tokens), `TOOL` (each tool call), `HTTP` (each outbound request, recorded by egress). The `traceparent` travels agentd → sandbox (`TRACEPARENT` environment variable set per `exec`, read by the `http_request` helper) → egress, so outbound requests nest under the tool that made them.

## 6. Sandbox

- `Sandbox` interface: `Acquire(ctx, sessionID) (Box, error)`, `Box.Exec(ctx, cmd, timeout) (ExecResult, error)`, `Box.ReadFile/WriteFile`, `Box.Destroy`. Drivers: `docker` (production) and `memory` (tests).
- Container: image `agents-sandbox`, non-root user, `--read-only` root filesystem, per-session volume at `/workspace`, `--cap-drop ALL`, `--security-opt no-new-privileges`, 1 CPU, 512 MB, 256 PIDs, network `sandbox-net` (`internal: true`, no route out), environment `HTTPS_PROXY`/`HTTP_PROXY` = egress, internal CA mounted into the trust store, `SANDBOX_TOKEN`.
- `SANDBOX_TOKEN = base64url(session_id | expires_unix | HMAC-SHA256(key, session_id | expires_unix))`, valid until lease expiry plus a margin; the key is shared by agentd and egress.
- Warm pool of 2 started containers; a claimed container receives its token and volume; containers are destroyed after the session and never reused across sessions.
- `bash` runs via `docker exec` with a 120 s timeout; combined output capped at 64 KB with a truncation marker. `read_file`/`write_file` resolve paths inside `/workspace` only, rejecting `..` and symlinks that escape.
- `http_request` is executed inside the sandbox by a small helper (`/usr/local/bin/http-request`) so the request really leaves through the sandbox network and the proxy.

## 7. Egress proxy

1. Accept `CONNECT host:port`; require `Proxy-Authorization: Bearer <SANDBOX_TOKEN>`; verify signature and expiry → the session.
2. Terminate TLS with a leaf certificate for `host` signed by the internal CA (cached per host, 24 h validity); read the inner HTTP request.
3. Allowlist: the session's `allow` patterns (`METHOD host/path`, `*` matches one path segment). No match → `403`, audit `denied_allowlist`.
4. Connect-time SSRF guard: resolve the host; reject loopback, private (RFC 1918, ULA), link-local, unspecified and metadata addresses, including IP literals and IPv4-mapped IPv6; never follow redirects. A configured exception list (`fakeapi`'s address in development) is the only bypass.
5. Credential injection: map host → integration (`fakeapi.local` → `fakeapi`); fetch the org's token from vault (60 s cache); set `Authorization: Bearer <token>`, replacing anything the sandbox sent.
6. Forward over a new TLS connection (or plain HTTP to `fakeapi` in development), stream the response back, record an `HTTP` span and an audit row (no bodies).

## 8. Vault

- `vault.secrets(org_id, integration, key_id, nonce, ciphertext, updated_at, PRIMARY KEY (org_id, integration))`, AES-256-GCM with `org_id|integration` as additional data, so a ciphertext cannot be moved to another org.
- Master key from `VAULT_MASTER_KEY` (32 bytes, base64); `key_id` recorded for future rotation.
- `PUT /secrets/{org}/{integration}` with the agentd token; `GET` with the egress token only. Every read is audited.

## 9. Failure handling and security cases

| Failure | Behaviour |
|---|---|
| Worker dies mid-turn | Lease expires within 10 s; another worker replays and continues; the old worker's writes fail on the epoch check |
| Messages API overloaded or unreachable | Jittered backoff, 5 attempts, then `FAILED` |
| Model asks for an unknown tool or invalid input | `TOOL_RESULT` error for the model; nothing runs |
| Command hangs | Killed after 120 s; "timeout" result |
| Container dies | New container; the model is told the workspace was lost |
| Request outside the allowlist or to an internal address | `403` from egress, audited, error result to the model |
| Vault unavailable | Egress fails closed (`503`); never forwards without the credential it should inject |
| Client cancels | `CANCELLED`, command killed, container destroyed, lease released |
| Postgres unavailable | No progress (no log, no step); workers retry; API `503` |

Security negative cases (each a test): direct Internet access from the sandbox fails (no route); `169.254.169.254`, `postgres:5432`, `vault:8320` and `127.0.0.1` via the proxy are refused; the sandbox environment and filesystem contain no integration token; a token for another session or an expired token is refused; a request that sets its own `Authorization` header has it replaced; `write_file("../../etc/x")` and symlink escapes are refused.

## 10. Testing (target ≥ 80% line coverage)

| Level | Examples |
|---|---|
| Unit | Conditional append (right/wrong `seq`, stale `epoch`); state rebuild from events; allowlist matching; SSRF address table (IPv4/IPv6 private, loopback, link-local, mapped, literals); AES-GCM round trip and tamper detection; sandbox token sign/verify/expiry; path confinement |
| Fuzz | Allowlist pattern matching; path normalisation |
| Agent loop with fakes | `scripted-model` + `memory` sandbox: single answer, multi-tool chain, tool error, loop limit, cancel mid-turn, unknown tool |
| Crash and recovery | Kill a worker after `TOOL_INTENT` (http) → new epoch, `fakeapi` has one issue; stale worker's append rejected; two workers racing for one session → one runs; `bash` intent without result → model told |
| Real infrastructure | Postgres (leases, `LISTEN/NOTIFY`), Docker (read-only root, no Internet, egress reachable), real TLS through egress; enabled by `DATABASE_URL` and Docker via `scripts/test-infra.sh` |
| Security | The negative cases in §9 |
| End to end | `scripts/up.sh`: Postgres, Jaeger, vault, egress, fakeapi, scripted-model, agentd; the demo scenario; kill and restart agentd mid-turn; trace visible in Jaeger; optional run against the real Messages API Layer |

## 11. Risks

| Risk | Mitigation |
|---|---|
| A hand-written TLS-terminating proxy is easy to get wrong | Standard `crypto/tls` and `net/http` only; short-lived leaf certificates; development-only CA; dedicated negative tests |
| Docker in tests is slow or unavailable | Logic tested through the `memory` sandbox; container tests opt-in |
| RAM on the laptop | Jaeger all-in-one (~100 MB) plus small Go binaries; the Inference Layer only when running against the real Messages API |
| Scope (seven components) | Plan split into ~11 tasks with one boundary each |

## 12. Rough task breakdown (the plan will refine it)

1. Workspace, shared config/db/migrations/OTel, docker compose, internal CA script
2. Event log: schema, conditional append, replay, leases (Postgres)
3. Vault service
4. fakeapi and scripted-model
5. Sandbox interface: memory driver and Docker driver, image, path confinement
6. Sandbox token and egress proxy core (CONNECT, TLS termination, allowlist, audit)
7. Egress SSRF guard and credential injection from vault
8. Agent loop (model client, tools, limits) with fakes
9. Workers, leases, recovery and cancellation
10. agentd HTTP API and SSE stream with resume; auth via the Messages API Layer
11. End to end: `up.sh`, demo scenario, crash test, Jaeger trace, README (EN + VI), handbook chapter 10 status
