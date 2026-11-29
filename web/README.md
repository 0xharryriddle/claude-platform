# Client Web UI

*English · [Tiếng Việt](README.vi.md)*

A browser chat client for the [Messages API](../api/) that also shows how each
request travelled through the platform: which L7 and backend answered, where
the time went (BFF → upstream and in the browser), token usage, and the raw
SSE events. It is the second half of the Client & Edge Layer; the first half is
the [Edge](../edge/).

Design: [spec](../docs/specs/2026-11-29-client-web-ui-design.md) ·
[plan](../docs/plans/2026-11-29-client-web-ui.md) ·
handbook chapter 7 ([EN](../docs/architecture-guide.html#c7)).

```
browser (Svelte SPA)                      web/bff (Go stdlib)                     upstream
 ┌─────────────────────────┐  same origin ┌───────────────────────────┐
 │ Sidebar: conversations  │─POST /api/──▶│ serves the embedded UI    │──▶ direct: Messages API :8080
 │ Thread: ‹ 1/3 › branches│  messages    │ picks target, adds key    │
 │ Composer: Enter/IME/Stop│◀─SSE─────────│ adds request-id,          │──▶ edge: https://10.100.0.1/ → L7 → backend
 │ Inspector               │ + headers    │   traceparent             │
 └──────────┬──────────────┘              │ httptrace → Server-Timing │
            │ localStorage                └───────────────────────────┘
```

| Piece | Where | What it does |
|---|---|---|
| BFF | `bff/` | Serves the UI (`go:embed`), lists targets without URLs or keys, proxies `POST /api/messages?target=NAME` with the target's key, a new `request-id` and `traceparent`, flushes every SSE chunk, cancels upstream when the browser aborts, adds `Server-Timing` (dns, connect, tls, ttfb) |
| SSE and transport | `ui/src/lib/sse.ts`, `stream.ts` | Incremental parser (lines and UTF-8 characters split across chunks), browser timings, outcome: ok, http_error, stream_error, broken (no `message_stop`), stopped, network_error |
| Conversation tree | `ui/src/lib/tree.ts` | `parentId`/`childrenIds`/`currentId`; edit and regenerate add siblings; the thread is the path to `currentId` |
| Context builder | `ui/src/lib/request.ts` | Handbook §7.1: system prompt and second-to-last turn carry `cache_control`; empty assistant turns are dropped so roles keep alternating |
| Store | `ui/src/lib/store.ts` | One `localStorage` entry, saved at most every 300 ms and on page hide; unreadable saved data is never overwritten |
| Components | `ui/src/components/` | Sidebar, thread with auto-scroll, messages with branch switching and error cards (429 countdown, Retry), IME-safe composer with Stop, block markdown (no raw HTML), inspector |

## Run it

Needs Go 1.25, Node 24 and pnpm.

```bash
pnpm --dir web/ui install && pnpm --dir web/ui build      # builds into web/bff/dist
(cd edge && go run ./cmd/backend --listen 127.0.0.1:8000)  # a fake Messages API
(cd web/bff && go run . --targets ../targets.example.json) # http://127.0.0.1:8090
```

`targets.example.json` has `local` (the fake backend) and `direct` (the
Messages API on `:8080`, key from `PLATFORM_API_KEY`; see
[api/README](../api/README.md) and `source api/target/dev-keys.env`). Every
target in the file must be usable, so drop `direct` if the API is not running.
For UI work with hot reload, `pnpm --dir web/ui dev` proxies `/api` to the BFF.

**Through the Edge lab** (the `edge` target goes through anycast, XDP L4 and
L7):

```bash
docker compose -f lab/docker-compose.yml --profile web build web   # build first, with the lab down
lab/scripts/up.sh
docker compose -f lab/docker-compose.yml --profile web up -d web
lab/scripts/check-web.sh                                            # one request through the edge target
```

The `web` container sits on the lab's `internet` network at `10.0.0.20` with a
route to the VIP through the isp, and publishes `127.0.0.1:8090`. Set
`PLATFORM_API_KEY` before `up` to also enable the `direct` target (it reaches
the host's Messages API through `host.docker.internal`). Building the image
while the 15-node lab runs crashed Docker Desktop's VM twice on a 16 GB
machine, hence the order above.

## The inspector

Click **Inspect** under an answer:

- **Route:** target, `request-id`, the `traceparent` the BFF started,
  `x-l7` and `x-backend` (edge target only).
- **Timing:** the BFF's upstream phases from `Server-Timing` (grey) and the
  browser's first byte, first token and total (accent) on one axis.
- **Usage:** input, output and cache-read tokens, `stop_reason`, tokens/s.
- **Status:** outcome, HTTP status, error type and message, `retry-after`.
- **Raw events:** the first 500 SSE events as JSON.

## Tests

```bash
(cd web/bff && go test -race ./...)   # BFF
pnpm --dir web/ui test                # pure logic (Vitest); `cover` for coverage
pnpm --dir web/ui build && pnpm --dir web/ui e2e   # Playwright, installed Google Chrome
```

The Playwright run starts the fake backend on `:18000` and the BFF on `:18090`
itself.

## Results

- **BFF:** 15 Go tests, coverage **85.5 %**: key never echoed, targets hide
  URLs and keys, the first SSE event reaches the client before the upstream
  finishes, a client cancel cancels the upstream request, errors in the
  Anthropic envelope (400, 413, 502), `Server-Timing` with and without a
  reused connection.
- **UI logic:** 54 Vitest tests over `src/lib`, coverage **100 %** of lines
  (98.8 % of statements).
- **Playwright:** 6 flows pass — streaming, Stop keeps the partial answer,
  edit makes `2/2` and switching back shows the first question, reload keeps
  history, a 429 shows `rate_limit_error` with a countdown and Retry, the
  inspector shows `x-backend` and the BFF's ttfb.
- **Lab:** through the edge target, `check-web.sh` gets 200 via `l7-a2` →
  `backend-1` with `Server-Timing: connect;dur=0.3, tls;dur=2.6, ttfb;dur=3.9`.
- **Found by the end-to-end run:** the first store debounced saves by 300 ms,
  and a stream changes the state on every token, so nothing was saved until
  the stream ended; a reload right after an answer lost the chat. Saves are
  now throttled and flushed on page hide.

## Learned from Open WebUI (not copied)

Studied from a shallow clone: the conversation tree, markdown rendered as
components, auto-scroll that stops when the user scrolls up, IME-safe Enter,
greys mixed from two seed colours. Not taken: generation on the server over
socket.io (an answer here ends when the tab closes), its size (a 6 942-line
chat component, about 120 dependencies). Its licence forbids removing its
branding beyond 50 users, so no code or look was copied.
