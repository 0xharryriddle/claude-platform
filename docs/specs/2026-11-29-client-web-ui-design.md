# Client Web UI — Design Spec

- **Date:** 2026-11-29
- **Status:** Design approved in conversation; written spec awaiting review
- **Scope:** Second half of the *Client & Edge Layer* of *Build Claude Platform from scratch*: a browser chat client for the Messages API that also shows how each request travelled through the platform (route, timings, usage, errors). A Svelte single-page app served by a small Go backend-for-frontend (BFF) that holds the API key and measures the upstream leg.
- **Handbook:** chapter 7 (Client Layer: conversation tree, context builder, SSE parsing, retry after a disconnect), chapter 6 (errors and retries), chapter 8 (the edge path the `edge` target exercises)
- **Prior art:** Open WebUI (studied from a shallow clone of commit `926f826`). Kept: the message tree (`parentId`/`childrenIds`/`currentId`), markdown rendered as components rather than raw HTML, auto-scroll that stops when the user scrolls up, IME-safe Enter handling, a grey scale mixed from two seed colours. Not kept: its server-side generation over socket.io, its size (a 6 942-line chat component, about 120 dependencies). Open WebUI's licence forbids removing its branding beyond 50 users, so nothing is copied: mechanisms only, code and look written from scratch.

## 1. Goals

**Success criteria**

1. A user opens `http://127.0.0.1:8090`, picks a target (`direct` = Messages API, `edge` = the anycast VIP of the Edge lab) and a model, and chats with streamed answers.
2. Every assistant answer has an inspector showing route headers (`request-id`, `traceparent`, `x-l7`, `x-backend`), a timing waterfall that joins the BFF's upstream timings (DNS, connect, TLS, first byte) with the browser's (first byte, first token, total), usage (input, output, cache-read tokens, `stop_reason`, tokens/s), status (HTTP status, error type, `retry-after`, broken or stopped) and the raw SSE event log.
3. Conversations are trees: editing a user turn or regenerating an answer adds a sibling, and a `‹ 1/3 ›` control switches branches. Several conversations live in a sidebar and survive a reload.
4. Stop cancels the request end to end (browser → BFF → upstream) and keeps the partial answer.
5. Tests: Go unit tests for the BFF, Vitest for the pure logic, Playwright for the critical flows; ≥ 80 % line coverage of handwritten code.
6. English README with a Vietnamese companion; handbook chapter 7 marked with build status; roadmap row updated.

**Non-goals**

- Generation that survives closing the tab, multi-tab sync of an in-flight answer.
- "Continue" after a broken answer by prefill (handbook §7.3): the Messages API template closes a trailing assistant turn and opens a new one, so prefill is not supported upstream. The UI offers Retry (resend the whole turn) instead.
- Automatic retries. Errors are shown, not hidden; Retry is a button (the handbook's "only the client retries" is respected by having no other tier retry, and the user is that client).
- Rich markdown: tables, KaTeX, syntax highlighting, HTML. Text paragraphs and fenced code blocks only.
- Tool use, file uploads, images, the Managed Agents API.
- User accounts, server-side storage, authentication of the BFF (it listens on loopback only).

## 2. Decisions taken during design

| Question | Decision |
|---|---|
| What the UI is for | Chat plus an inspector of each request's path through the platform |
| Mechanisms rebuilt from Open WebUI | Conversation tree with branches; several conversations with saved history |
| Architecture | Svelte 5 + Vite + Tailwind v4 + TypeScript SPA, built to static files and embedded in a Go stdlib BFF |
| Why a BFF | Keeps the API key out of the browser, makes the API same-origin (no CORS), measures the upstream leg with `httptrace`, and reaches the Edge lab's internal networks |
| Persistence | Browser `localStorage`; no server state |
| Markdown | Split into text and code blocks, rendered as Svelte components; no `{@html}`, so no sanitizer |
| Retries | None automatic; a Retry button |
| Models | Listed in the BFF config per target (the Messages API has no `/v1/models`) |

## 3. Architecture

```
browser (Svelte SPA)                      web/bff (Go stdlib)                     upstream
 ┌─────────────────────────┐  same origin ┌───────────────────────────┐
 │ Sidebar: conversations  │─POST /api/──▶│ serves ui/dist (embed)    │──▶ direct: Messages API :8080
 │ Thread: ‹ 1/3 › branches│  messages    │ picks target, adds key    │
 │ Composer: Enter/IME/Stop│◀─SSE─────────│ adds request-id,          │──▶ edge: https://10.100.0.1/ → L7 → fake backend
 │ Inspector               │ + headers    │   traceparent             │
 └──────────┬──────────────┘              │ httptrace timings →       │
            │ localStorage                │   Server-Timing           │
            ▼                             └───────────────────────────┘
 {version: 1, chats: {id: {title, target, model, system, updatedAt,
                           history: {messages: {id: Message}, currentId}}}}
```

### 3.1 Layout

```
web/
  bff/                 Go module github.com/0xharryriddle/claude-platform/web/bff (go 1.25, stdlib only)
    main.go            flags, config loading, embed of ../ui/dist, listener
    config.go          targets file parsing and validation
    proxy.go           POST /api/messages
    timing.go          httptrace → Server-Timing
    targets.go         GET /api/targets
  ui/                  pnpm project: Svelte 5, Vite, Tailwind v4, TypeScript, Vitest, Playwright
    src/lib/{sse,stream,tree,store,markdown,request}.ts
    src/components/{Sidebar,Thread,Message,Composer,TargetPicker,Inspector}.svelte
    e2e/               Playwright specs
  targets.example.json
  Dockerfile           build ui, build bff, alpine runtime
  README.md, README.vi.md
lab/docker-compose.yml gains a `web` service (profile `web`)
edge/backend           gains an `error_status` admin knob (default 500) so tests can provoke 429
```

## 4. BFF (`web/bff`)

**Config** (`--targets targets.json`, `--listen 127.0.0.1:8090`):

```json
{"targets": [
  {"name": "direct", "url": "http://host.docker.internal:8080", "key_env": "PLATFORM_API_KEY",
   "models": ["smollm2-135m-instruct"]},
  {"name": "edge", "url": "https://10.100.0.1", "ca_file": "/certs/ca.pem", "key_env": "",
   "models": ["fake-model"]}
]}
```

Startup fails if a target name repeats, a URL does not parse, a CA file does not load, or a non-empty `key_env` is unset.

**Routes**

| Route | Behaviour |
|---|---|
| `GET /api/targets` | `[{name, models}]`; never URLs or keys |
| `POST /api/messages?target=NAME` | Body ≤ 1 MiB, must be JSON. Forwarded to `{url}/v1/messages` with `x-api-key` (when set), `anthropic-version`, a new `request-id` (`req_` + 24 hex) and a new `traceparent`. Response status and the headers `content-type`, `request-id`, `retry-after`, `x-l7`, `x-backend` are copied, `Server-Timing` is added, then the body is streamed with a flush after every write |
| `GET /*` | The embedded SPA (`index.html` for unknown paths) |

**Timings** (`httptrace.ClientTrace`, in ms): `dns`, `connect`, `tls`, `ttfb` (request written → first response byte), emitted as `Server-Timing: dns;dur=0.4, connect;dur=1.2, tls;dur=3.1, ttfb;dur=212.0`. A reused connection reports only `ttfb`. One `http.Transport` per target.

**Errors** use the Anthropic shape `{"type":"error","error":{"type":…,"message":…}}`:

| Case | Status, error type |
|---|---|
| Unknown or missing target | 400 `invalid_request_error` |
| Body over 1 MiB or not JSON | 413 / 400 `invalid_request_error` |
| Upstream unreachable or TLS failure | 502 `api_error`, message starts with `upstream:` |
| Upstream answered (any status) | Passed through unchanged |

Cancellation: the upstream request uses the incoming request's context, so a browser abort closes the upstream connection.

## 5. Browser app (`web/ui`)

### 5.1 Pure logic (`src/lib`, no DOM)

| Module | Contract |
|---|---|
| `sse.ts` | `createParser(onEvent)` with `feed(chunk: Uint8Array)`; decodes with `TextDecoder({stream: true})` so a UTF-8 character split across chunks survives; handles lines split across chunks, `\r\n`, multi-line `data:`, comments (`:`) |
| `stream.ts` | `send(target, body, signal)` → async iterator of `{type, data}` plus a `metrics` object: `requestStart`, `firstByte`, `firstToken`, `end`, `outputTokens`, `tokensPerSecond`, response headers, parsed `Server-Timing`, `outcome` ∈ `ok`, `http_error`, `stream_error`, `broken` (ended without `message_stop`), `stopped`, `network_error` |
| `tree.ts` | Immutable functions over `History = {messages: Record<id, Message>, currentId}`: `add(h, parentId, msg)`, `path(h, id)` (root → id), `siblings(h, id)`, `switchTo(h, id)` (then the deepest last child), `editUser(h, id, text)` (sibling user turn), `regenerate(h, assistantId)` (sibling assistant turn placeholder) |
| `request.ts` | `buildRequest(chat, leafId)` per handbook §7.1: `system` as a text block with `cache_control` when set, messages from `path`, `cache_control` on the second-to-last message, `stream: true`, `max_tokens` from the chat (default 1024) |
| `markdown.ts` | `blocks(text)` → `[{kind: 'text', text} | {kind: 'code', lang, text, open}]`; an unclosed fence while streaming is a code block with `open: true` |
| `store.ts` | Svelte store of `{version: 1, chats}` saved to `localStorage["cp.chats"]` on change (debounced 300 ms). A save that throws (quota) or a load that finds invalid JSON sets `storageError`; after a failed load nothing is written back, so the stored data is never overwritten |

`Message = {id, role, text, parentId, childrenIds, createdAt, meta?}`; `meta` holds the inspector data of an assistant turn (metrics, headers, usage, status, up to 500 raw events).

### 5.2 Components

| Component | Behaviour |
|---|---|
| `Sidebar` | New chat, list by `updatedAt`, rename (inline), delete (with confirm), title = first 40 chars of the first user turn |
| `TargetPicker` | Target and model from `/api/targets`, per chat; system prompt field |
| `Thread` | Renders `path(currentId)`; sticks to the bottom while streaming unless the user scrolled more than 80 px up; a "jump to bottom" button appears then |
| `Message` | Markdown blocks (code with a Copy button), `‹ i/n ›` when siblings exist, Edit (user), Regenerate and Copy (assistant), labels for stopped, broken, error; error card with type, message, a `retry-after` countdown on 429 and a Retry button |
| `Composer` | Auto-growing textarea; Enter sends, Shift+Enter is a newline, nothing is sent while `isComposing`; Send turns into Stop while streaming |
| `Inspector` | Per assistant turn, collapsible: route, waterfall (BFF and browser timings on one axis), usage, status, raw events |

Theme: Tailwind v4, a neutral oklch grey scale mixed from a background and a foreground seed with `color-mix`, light and dark following `prefers-color-scheme`.

## 6. Running with the Edge lab

The lab's networks are `internal`, so the BFF runs as a `web` container (compose profile `web`) attached to `internet` (10.0.0.20) for the VIP and to a normal bridge that publishes `127.0.0.1:8090`. Its entrypoint adds `10.100.0.0/16 via 10.0.0.2` (the isp) and needs `NET_ADMIN`. It mounts `lab/certs` for the CA. The `direct` target reaches the Messages API on the host through `host.docker.internal:8080` with `PLATFORM_API_KEY` from `api/target/dev-keys.env`. Without the lab, the BFF also runs on the host (`go run ./web/bff`) against the Messages API or a local `edge/cmd/backend`.

## 7. Failure handling

| Failure | Behaviour |
|---|---|
| 4xx/5xx from upstream | Error card from the JSON body; 429 shows a countdown from `retry-after`; Retry resends the same turn as a new sibling |
| Upstream unreachable | 502 from the BFF, shown the same way |
| `event: error` mid-stream | Partial text kept, labelled with the error |
| Stream ends without `message_stop` | Partial text kept, labelled broken |
| Stop | `AbortController` aborts; partial text kept, labelled stopped |
| Network failure before a response | `network_error`, Retry offered |
| `localStorage` full or corrupt | Banner with the error; the session keeps working in memory; corrupt stored data is left untouched |

## 8. Testing (target ≥ 80 % line coverage of handwritten code)

- **Go** (`httptest` upstream): key added and never echoed; `/api/targets` exposes no URL or key; header copy list and `Server-Timing` present; the first SSE event reaches the client before the upstream finishes; a client cancel cancels the upstream request; unknown target 400; oversize body 413; upstream down 502 in the Anthropic shape; config validation failures.
- **Vitest:** the SSE parser on chunk boundaries inside a line and inside a UTF-8 character, CRLF, multi-line data; tree operations and branch switching; `buildRequest` cache breakpoints; markdown with an open fence; store on quota error and on corrupt JSON.
- **Playwright** (headless Chromium, BFF against a local `edge/cmd/backend`): send and stream; Stop keeps partial text; edit creates a branch and `‹ 1/2 ›` switches; reload keeps history; 429 shows the error card; the inspector shows `x-backend` and a TTFB.
- **Lab check:** `lab/scripts/check-web.sh` sends one request through the `web` container to the `edge` target and asserts `x-l7`, `x-backend` and `Server-Timing` in the response.

## 9. Risks

- **Tooling downloads:** pnpm packages and Playwright's Chromium (about 150 MB) are fetched on first use; the plan asks before downloading.
- **`localStorage` ceiling** (about 5 MB per origin): long histories with raw event logs fill it; raw events are capped at 500 per turn and the error is surfaced. IndexedDB is the upgrade path.
- **`host.docker.internal`** must resolve inside the lab container (Docker Desktop provides it).
- **Server-Timing on a streamed response** must be a header, so it carries only the timings known before the body starts; the BFF's total duration is not reported.

## 10. Rough task breakdown (the plan will refine it)

1. BFF: config, `/api/targets`, `/api/messages` proxy with streaming, cancellation and errors.
2. BFF timings (`Server-Timing`) and the `error_status` knob in the edge fake backend.
3. UI scaffold (Svelte, Vite, Tailwind, Vitest), SSE parser and `stream.ts`.
4. Conversation tree, request builder, store.
5. Components: sidebar, thread, message, composer, target picker; markdown.
6. Inspector.
7. Embed in the BFF, Dockerfile, lab `web` service, `check-web.sh`.
8. Playwright flows, README (EN + VI), handbook chapter 7 status, roadmap row.
