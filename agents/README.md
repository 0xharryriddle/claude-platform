# Managed Agents Layer

*English · [Tiếng Việt](README.vi.md)*

A durable agent runtime in Go. A client creates a session, sends a message,
and an agent works on it: it calls the model, runs tools in a sandboxed
container, makes HTTPS requests through an egress proxy that holds the
credentials, and streams every step back. Kill a worker in the middle of a
turn and another one finishes it from the event log.

Design: [spec](../docs/specs/2026-11-29-managed-agents-layer-design.md) ·
[plan](../docs/plans/2026-11-29-managed-agents-layer.md) ·
handbook chapter 10 ([EN](../docs/architecture-guide.html#c10)).

## Services

| Module | Port | Role | Trust |
|---|---|---|---|
| `agentd/` | 8200 | REST/SSE API, worker pool, agent loop, sandbox lifecycle, event log | Writes secrets, never reads them |
| `egress/` | 8300 | TLS-terminating proxy: per-session allowlist (`METHOD host/path`), SSRF guard, credential injection, audit, HTTP spans | Only service that reads secrets |
| `vault/` | 8320 | AES-256-GCM secret store; `PUT` with the agentd token, `GET` with the egress token, every read audited | Holds the master key |
| `fakeapi/` | 8310 | Stand-in external API (issues), deduplicates on `Idempotency-Key`, answers after 2 s | — |
| `scriptedmodel/` | 8090 | Messages API that replays a script, for deterministic demos | — |
| `shared/` | — | Session config, signed sandbox tokens, OpenTelemetry setup, DB helpers | — |
| `sandbox/` | — | Sandbox image: Alpine, bash, Python, curl, the `http-request` helper | Untrusted code runs here |

Sandboxes run as uid 1000 with a read-only root, a tmpfs `/workspace`, all
capabilities dropped, 1 CPU / 512 MB / 256 PIDs, on an internal network whose
only peer is egress. The sandbox token (HMAC, scoped to one session) travels in
the proxy URL; no API credential ever enters the sandbox.

## How a turn runs

```
client ──POST /messages──▶ agentd ──USER_MESSAGE──▶ event log (Postgres)
                              │ worker claims the lease (epoch+1, ttl 10 s, renew 3 s)
                              ▼
            MODEL_REQUESTED → Messages API → MODEL_RESPONDED
            TOOL_INTENT (idempotency key) → sandbox → TOOL_RESULT   ← repeat
            ASSISTANT_DONE | FAILED (25 model calls, 120 s/tool, 15 min/turn)
```

Every append is conditional on the next `seq` and the worker's lease epoch, so
a worker that lost its lease cannot write. A new worker replays the log:
an `http_request` intent without a result is re-run with the same
`Idempotency-Key` (the API deduplicates); a shell command is not re-run, and
the model is told it may or may not have completed. Traces: one per turn,
`AGENT` → `CHAT_MODEL` / `TOOL` → `HTTP` (recorded by egress), in Jaeger.

## API

Authentication: `x-api-key` or `Authorization: Bearer`, verified by the
Messages API Layer's auth service (or `--dev-keys` for demos). Errors use the
Anthropic error envelope.

| Endpoint | Behaviour |
|---|---|
| `POST /v1/sessions` | `{system, tools, integrations, allow}` → `201 {id, status}` |
| `POST /v1/sessions/{id}/messages` | `{content}` → `202`; `409` while a turn runs |
| `GET /v1/sessions/{id}/events` | SSE (`id`, `event`, `data`); resumes after `Last-Event-ID` |
| `GET /v1/sessions/{id}` | `{id, status, last_seq}` |
| `POST /v1/sessions/{id}/cancel` | `CANCELLED`, sandbox destroyed, lease released |
| `PUT /v1/integrations/{name}` | `{token}` → vault; `204`; never readable back |

## Run it

Needs Docker, Go 1.25, `openssl`, `jq`.

```bash
./scripts/up.sh            # compose (Postgres, Jaeger, egress, vault, fakeapi) + scripted-model + agentd
./scripts/demo.sh          # in another terminal: one session, events streamed, then fakeapi's issues
./scripts/crash-demo.sh    # SIGKILL agentd after the http_request intent; the turn still ends with one issue
./scripts/security-check.sh  # security negatives from the sandbox network, with the audit rows
```

Jaeger UI: <http://127.0.0.1:16686> (service `agentd`). With the Messages API
Layer running (`../api/scripts/up.sh --real-model`), `./scripts/up.sh
--real-model` uses it for the model and for API keys.

## Tests

```bash
GOTOOLCHAIN=local go test ./...                       # in any module: unit tests, memory fakes
AGENTS_DOCKER_TESTS=1 ./scripts/test-infra.sh         # all modules, with Postgres and Docker
```

## Results

Measured on this machine (Go 1.25, Docker Desktop):

- **106 tests** across the six modules, all passing with Postgres and Docker
  (`AGENTS_DOCKER_TESTS=1 ./scripts/test-infra.sh`). Coverage **81.1 %** of
  handwritten code (59.2 % counting generated protobuf code and the `main.go`
  wiring, which the scripts below exercise).
- `demo.sh`: the scripted agent writes `report.py`, runs it in the sandbox and
  files issue #1; fakeapi records the vault token that egress injected, and the
  sandbox's environment and files contain no credential.
- `crash-demo.sh`: agentd is killed while the issue request is in flight; the
  intent is at epoch 1, its result and the rest of the turn at epoch 2, and
  fakeapi holds exactly one issue.
- `security-check.sh`: no direct route from the sandbox network to the
  Internet, `169.254.169.254`, Postgres, the vault or the host; the proxy
  answers 407 without a token; with one, a non-allowlisted host is
  `denied_allowlist` and every internal target, even allowlisted, is
  `denied_ssrf`. Every refusal has an audit row.
- Jaeger: one trace per turn, `AGENT` → `CHAT_MODEL` / `TOOL`, with egress's
  `HTTP` span under `tool http_request`.
- With `--real-model`, a session through the Messages API Layer (key checked
  by its auth service over gRPC) is answered by SmolLM2-135M: "…the capital of
  France is Paris."
