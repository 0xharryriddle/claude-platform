# Client Web UI Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A browser chat client for the Messages API with a per-request inspector (route, timings, usage, errors), conversation trees and saved history, served by a Go BFF that holds the key and can reach the Edge lab.

**Architecture:** `web/ui` is a Svelte 5 SPA built by Vite into `web/bff/dist`; `web/bff` is a stdlib Go binary that embeds it, proxies `POST /api/messages` to a named target and adds `Server-Timing`. Pure logic lives in `web/ui/src/lib` and is unit-tested; components are exercised by Playwright.

**Tech Stack:** Go 1.25 (`GOTOOLCHAIN=local`, stdlib only), Svelte 5, Vite, TypeScript, Tailwind CSS v4 (`@tailwindcss/vite`), Vitest + `@vitest/coverage-v8`, Playwright (Chromium), pnpm, Docker Compose.

**Spec:** `docs/specs/2026-11-29-client-web-ui-design.md`

## Global Constraints

- BFF listens on `127.0.0.1:8090` by default; routes `GET /api/targets`, `POST /api/messages?target=NAME`, `GET /*` (SPA, `index.html` fallback).
- Request body ≤ 1 MiB (1 << 20). Errors use `{"type":"error","error":{"type":…,"message":…}}`: unknown/missing target 400 `invalid_request_error`, body too large 413 `invalid_request_error`, invalid JSON 400 `invalid_request_error`, upstream unreachable 502 `api_error` with message prefix `upstream: `.
- Upstream request headers: `x-api-key` (when the target has a key), `anthropic-version: 2023-06-01`, `content-type: application/json`, `request-id: req_` + 24 lowercase hex, `traceparent: 00-<32 hex>-<16 hex>-01`.
- Response headers copied from upstream: `content-type`, `request-id`, `retry-after`, `x-l7`, `x-backend`; the BFF sets `request-id` to its own value when upstream sends none, and echoes the `traceparent` it sent (Task 6). `Server-Timing` names: `dns`, `connect`, `tls`, `ttfb`, durations in ms with one decimal.
- Upstream transport per target: dial timeout 5 s, TLS handshake timeout 5 s, response header timeout 60 s, no overall timeout (streams may be long).
- `localStorage` key `cp.chats`, shape `{version: 1, chats: Record<id, Chat>}`, save debounced 300 ms; raw events capped at 500 per assistant turn.
- Auto-scroll threshold 80 px. Chat title = first 40 characters of the first user turn. Default `max_tokens` 1024.
- Lab: `web` container at `10.0.0.20` on `internet`, route `10.100.0.0/16 via 10.0.0.2`, published `127.0.0.1:8090`, compose profile `web`.
- No new Go dependencies. JS dependencies limited to: `svelte`, `@sveltejs/vite-plugin-svelte`, `vite`, `typescript`, `svelte-check`, `tailwindcss`, `@tailwindcss/vite`, `vitest`, `@vitest/coverage-v8`, `@playwright/test`. Versions = latest at install; `pnpm-lock.yaml` committed.
- Ask before the first `pnpm install` and before `playwright install chromium` (downloads).
- No CI, no repo-hygiene additions. Build Go with `-p 2`.
- Commits: conventional commits with scope `web`; body names "Client Web UI — Task N: …" in full words; no attribution trailer.
- Docs English-first with `.vi.md` companions. Nothing copied from Open WebUI.

## Decisions this plan makes against the spec's wording

- `go:embed` cannot reach a parent directory, so Vite builds into `web/bff/dist` (git-ignored except `dist/.gitkeep`) and the BFF embeds `all:dist`. Without a built UI, `GET /` answers 503 `UI not built: run pnpm --dir web/ui build`.
- The BFF is one `package main` (files as the spec lists); tests live in the same package.
- The spec's `stream.ts` is split: `stream.ts` (transport and metrics) and `turn.ts` (applying events to a message, running one turn). `keys.ts` holds the Enter/IME rule and `inspect.ts` the waterfall maths, so both are unit-testable.
- Coverage target applies to `web/bff` (Go) and `web/ui/src/lib` (Vitest); components are covered by Playwright and not counted.
- The edge fake backend answers `error_status` 429 with `rate_limit_error` and `retry-after: 1`; other statuses keep `api_error`.

## Review Focus

1. A new turn sent after a failed or stopped-empty assistant turn must still produce a valid request (no empty assistant content, no two user turns in a row) → Task 4 test `buildRequest drops empty assistant turns and joins user turns`.
2. Tokens arriving after the user switched or deleted the chat must not land in another chat or recreate the deleted one → Task 4 test `patchMessage ignores a missing chat or message`.
3. Enter pressed during IME composition (`isComposing` or `keyCode 229`) must not send; whitespace-only input must not send → Task 5 test `shouldSend respects IME, Shift and empty input`.
4. An upstream error with a non-JSON body (an HTML 502 page, an empty body) must still show an error with the status → Task 3 test `send reports http_error for a non-JSON body`.
5. Stored data with an unknown `version` or a wrong shape must not crash the app or be overwritten → Task 4 test `store refuses an unknown version and never writes`.

---

### Task 1: BFF proxy

**Files:**
- Create: `web/bff/go.mod` (module `github.com/0xharryriddle/claude-platform/web/bff`, go 1.25.0), `web/bff/main.go`, `web/bff/config.go`, `web/bff/targets.go`, `web/bff/proxy.go`, `web/bff/dist/.gitkeep`, `web/targets.example.json`
- Modify: `.gitignore` (add `web/bff/dist/*`, `!web/bff/dist/.gitkeep`, `web/ui/node_modules/`, `web/ui/test-results/`, `web/ui/playwright-report/`, `web/ui/coverage/`)
- Test: `web/bff/config_test.go`, `web/bff/proxy_test.go`

**Interfaces:**
- Produces:
  - `type TargetConfig struct{ Name, URL, CAFile, KeyEnv string; Models []string }` (JSON `name`, `url`, `ca_file`, `key_env`, `models`)
  - `type target struct{ TargetConfig; base *url.URL; key string; client *http.Client }`
  - `func parseConfig(data []byte, getenv func(string) string) ([]*target, error)`
  - `func newHandler(targets []*target, ui fs.FS) http.Handler`
  - `func writeError(w http.ResponseWriter, status int, typ, msg string)`
  - main flags `--targets` (default `web/targets.example.json`), `--listen` (default `127.0.0.1:8090`)

- [ ] **Step 1: Write the failing tests**

`config_test.go`: `TestParseConfigValid` (two targets, `key_env` read through the fake `getenv`), `TestParseConfigRejects` table: duplicate name, URL `"::"`, missing CA file, `key_env: "K"` with `K` unset, empty targets list — each returns an error naming the target.

`proxy_test.go` (upstream = `httptest.Server`, handler built with `newHandler`, UI = `fstest.MapFS{"index.html": …}`):
- `TestTargetsHideURLAndKey`: body equals `[{"name":"t","models":["m"]}]`; contains neither the URL nor the key.
- `TestProxyAddsKeyAndIDs`: upstream sees `x-api-key: secret`, `anthropic-version: 2023-06-01`, `request-id` matching `^req_[0-9a-f]{24}$`, `traceparent` matching `^00-[0-9a-f]{32}-[0-9a-f]{16}-01$`; client response has the same `request-id`; no response header or body byte contains `secret`.
- `TestProxyCopiesHeaders`: upstream sets `x-l7`, `x-backend`, `retry-after`, `request-id`, `x-other`; client sees the first four with upstream's `request-id`, not `x-other`; status 429 and body passed through unchanged.
- `TestProxyStreamsBeforeUpstreamEnds`: upstream writes `event: message_start\n…\n\n`, flushes, then blocks until the test ends; client reads that event within 2 s.
- `TestClientCancelCancelsUpstream`: upstream waits on `r.Context().Done()` and signals a channel; client cancels its context after the first byte; the signal arrives within 2 s.
- `TestProxyErrors` table: no `target` → 400, unknown target → 400, body of 1 MiB + 1 byte → 413, body `{` → 400, upstream closed (server stopped) → 502 with message prefix `upstream: `; all bodies decode to the error envelope.
- `TestSPAFallback`: `GET /chat/abc` returns `index.html`; with an empty `fs.FS`, `GET /` returns 503.

- [ ] **Step 2: Run them to verify they fail**

Run: `cd web/bff && GOTOOLCHAIN=local go test ./...`
Expected: FAIL (undefined: parseConfig, newHandler)

- [ ] **Step 3: Implement `config.go`, `targets.go`, `proxy.go`, `main.go`**

Transport values from Global Constraints; CA from `ca_file` into `tls.Config.RootCAs`. Validate the body with `json.Valid` after reading through `http.MaxBytesReader`. Copy the listed headers before `WriteHeader`, then `io.Copy` through a writer that calls `http.Flusher.Flush` after each `Write`. `main.go` embeds `//go:embed all:dist` and serves `fs.Sub(dist, "dist")`.

- [ ] **Step 4: Run tests and race**

Run: `cd web/bff && GOTOOLCHAIN=local go test -race -p 2 ./... && go vet ./...`
Expected: PASS, no vet output

- [ ] **Step 5: Commit**

```bash
git add .gitignore web/bff web/targets.example.json
git commit -m "feat(web): add the BFF proxy for the Messages API" -m "Client Web UI — Task 1: BFF configuration, target listing and streaming proxy with cancellation and Anthropic-shaped errors."
```

### Task 2: Server-Timing and the fake backend's error status

**Files:**
- Create: `web/bff/timing.go`, `web/bff/timing_test.go`
- Modify: `web/bff/proxy.go` (wrap the upstream request context), `edge/backend/server.go` (admin field and flag), `edge/cmd/backend/main.go` (`--error-status`, default 500), `edge/backend/server_test.go`

**Interfaces:**
- Consumes: `newHandler` (Task 1)
- Produces:
  - `type timings struct{ … }`; `func withTimings(ctx context.Context) (context.Context, *timings)`; `func (t *timings) header() string`
  - `func (s *Server) SetErrorStatus(code int)` in `edge/backend`; admin JSON field `error_status`

- [ ] **Step 1: Write the failing tests**

- `TestTimingHeaderFormat`: a `timings` filled with dns 0.4 ms, connect 1.25 ms, tls 3.1 ms, ttfb 212 ms gives exactly `dns;dur=0.4, connect;dur=1.3, tls;dur=3.1, ttfb;dur=212.0`.
- `TestTimingReusedConnection`: `GotConn` with `Reused: true` → header is only `ttfb;dur=…`.
- `TestProxySetsServerTiming`: through `newHandler`, response `Server-Timing` contains `ttfb;dur=`.
- `edge/backend`: `TestErrorStatus429` — `SetBehaviour(0, 0, 1)`, `SetErrorStatus(429)` → status 429, `retry-after: 1`, error type `rate_limit_error`; `TestAdminSetsErrorStatus` — POST `/_admin` `{"error_status": 503}` then a request with error rate 1 gets 503 `api_error`.

- [ ] **Step 2: Run them to verify they fail**

Run: `cd web/bff && GOTOOLCHAIN=local go test ./... ; cd ../../edge && GOTOOLCHAIN=local go test ./backend/`
Expected: FAIL (undefined: withTimings, SetErrorStatus)

- [ ] **Step 3: Implement**

`httptrace.ClientTrace` hooks: `DNSStart/Done`, `ConnectStart/Done`, `TLSHandshakeStart/Done`, `WroteRequest` → `GotFirstResponseByte` for ttfb; values rounded to 0.1 ms with `%.1f`. Backend: default error status 500; the status chooses the error type as in "Decisions".

- [ ] **Step 4: Run tests**

Run: `cd web/bff && GOTOOLCHAIN=local go test -race -p 2 ./... && cd ../../edge && GOTOOLCHAIN=local go test -race -p 2 ./backend/`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add web/bff edge/backend edge/cmd/backend
git commit -m "feat(web): report upstream timings and add the fake backend's error status" -m "Client Web UI — Task 2: Server-Timing from httptrace in the BFF; error_status admin knob (429 with retry-after) in the Edge fake backend."
```

### Task 3: UI scaffold, SSE parser and transport

**Files:**
- Create: `web/ui/package.json` (scripts `dev`, `build`, `check` = `svelte-check`, `test` = `vitest run`, `cover` = `vitest run --coverage`, `e2e` = `playwright test`), `web/ui/vite.config.ts` (svelte + tailwind plugins, `build.outDir: '../bff/dist'`, `emptyOutDir: true`, dev proxy `/api` → `http://127.0.0.1:8090`, Vitest `include: ['src/**/*.test.ts']`, coverage `include: ['src/lib/**']`), `web/ui/tsconfig.json`, `web/ui/svelte.config.js`, `web/ui/index.html`, `web/ui/src/main.ts`, `web/ui/src/App.svelte` (placeholder heading), `web/ui/src/app.css` (`@import "tailwindcss";`), `web/ui/src/lib/types.ts`, `web/ui/src/lib/sse.ts`, `web/ui/src/lib/stream.ts`
- Test: `web/ui/src/lib/sse.test.ts`, `web/ui/src/lib/stream.test.ts`

**Interfaces:**
- Produces (`types.ts`):
  - `type StreamEvent = {type: string; data: any}`
  - `type Outcome = 'ok' | 'http_error' | 'stream_error' | 'broken' | 'stopped' | 'network_error'`
  - `type Metrics = {requestStart: number; firstByte?: number; firstToken?: number; end?: number; status?: number; headers: Record<string,string>; serverTiming: Record<string,number>; outcome?: Outcome; error?: {type: string; message: string}}`
- Produces:
  - `sse.ts`: `createParser(onEvent: (e: StreamEvent) => void): {feed(chunk: Uint8Array): void; end(): void}` (`data` is the raw string; JSON parsing happens in `stream.ts`)
  - `stream.ts`: `parseServerTiming(h: string): Record<string, number>`; `send(target: string, body: unknown, signal: AbortSignal, now?: () => number): {events: AsyncIterable<StreamEvent>; metrics: Metrics}` using `fetch('/api/messages?target=' + encodeURIComponent(target))`

- [ ] **Step 1: Ask, then install**

Ask the user before downloading. Then: `pnpm --dir web/ui install` of the dependency list in Global Constraints (dev dependencies).

- [ ] **Step 2: Write the failing tests**

`sse.test.ts`:
- `parses events split across chunks inside a line` (`"event: a\nda"`, `"ta: 1\n\n"` → one event `{type:'a', data:'1'}`)
- `keeps a UTF-8 character split across chunks` (bytes of `"data: ệ\n\n"` split inside `ệ` → data `ệ`, no `�`)
- `handles CRLF, multi-line data and comments` (`": ping\r\nevent: x\r\ndata: a\r\ndata: b\r\n\r\n"` → data `"a\nb"`)
- `event without a type defaults to message`

`stream.test.ts` (stub `globalThis.fetch` with a `Response` over a `ReadableStream`, fake `now`):
- `send yields events and fills metrics` (status, headers `x-backend`, `serverTiming.ttfb`, `firstByte`, `firstToken` at the first `content_block_delta`, outcome `ok` after `message_stop`)
- `send marks broken when message_stop never arrives`
- `send reports stream_error on event error` (error type and message from the event's JSON)
- `send reports http_error with the JSON error` (429, `retry-after` in headers)
- `send reports http_error for a non-JSON body` (502 with body `<html>` → error `{type: 'http_error', message: 'HTTP 502'}`)
- `send reports stopped when aborted` and `network_error when fetch rejects`
- `parseServerTiming` on `"dns;dur=0.4, ttfb;dur=212.0"` → `{dns: 0.4, ttfb: 212}`

- [ ] **Step 3: Run them to verify they fail**

Run: `pnpm --dir web/ui test`
Expected: FAIL (cannot resolve `./sse`, `./stream`)

- [ ] **Step 4: Implement `sse.ts`, `stream.ts`, the scaffold**

- [ ] **Step 5: Run tests, type check, build**

Run: `pnpm --dir web/ui test && pnpm --dir web/ui check && pnpm --dir web/ui build && ls web/bff/dist/index.html`
Expected: tests PASS, `svelte-check` 0 errors, `index.html` exists

- [ ] **Step 6: Commit**

```bash
git add web/ui
git commit -m "feat(web): scaffold the UI and add the SSE parser and transport" -m "Client Web UI — Task 3: Svelte, Vite and Tailwind scaffold; incremental SSE parser; fetch transport with browser-side metrics and outcomes."
```

### Task 4: Conversation tree, request builder, turn runner and store

**Files:**
- Create: `web/ui/src/lib/tree.ts`, `web/ui/src/lib/request.ts`, `web/ui/src/lib/turn.ts`, `web/ui/src/lib/store.ts`
- Modify: `web/ui/src/lib/types.ts`
- Test: `tree.test.ts`, `request.test.ts`, `turn.test.ts`, `store.test.ts` beside them

**Interfaces:**
- Consumes: `send`, `StreamEvent`, `Metrics` (Task 3)
- Produces (`types.ts`):
  - `type Meta = {metrics: Metrics; usage?: {input_tokens?: number; output_tokens?: number; cache_read_input_tokens?: number}; stopReason?: string; events: StreamEvent[]; target: string}`
  - `type Message = {id: string; role: 'user' | 'assistant'; text: string; parentId: string | null; childrenIds: string[]; createdAt: number; meta?: Meta}`
  - `type History = {messages: Record<string, Message>; currentId: string | null}`
  - `type Chat = {id: string; title: string; target: string; model: string; system: string; maxTokens: number; updatedAt: number; history: History}`
  - `type State = {version: 1; chats: Record<string, Chat>}`
- Produces:
  - `tree.ts`: `add(h, parentId: string | null, m: Pick<Message,'id'|'role'|'text'|'createdAt'>): History`; `path(h, id: string): Message[]`; `siblings(h, id: string): string[]`; `switchTo(h, id: string): History`; `editUser(h, id: string, text: string, newId: string, now: number): History`; `regenerate(h, assistantId: string, newId: string, now: number): History`; `patch(h, id: string, f: (m: Message) => Message): History`
  - `request.ts`: `buildRequest(chat: Chat, leafId: string): object`
  - `turn.ts`: `applyEvent(m: Message, e: StreamEvent): Message`; `runTurn(o: {target: string; body: object; signal: AbortSignal; onUpdate: (f: (m: Message) => Message) => void; sendFn?: typeof send}): Promise<void>`
  - `store.ts`: `createStore(storage: Storage, now?: () => number): {state: Writable<State>; storageError: Writable<string | null>; patchMessage(chatId: string, msgId: string, f: (m: Message) => Message): void}`

- [ ] **Step 1: Write the failing tests**

`tree.test.ts`: `add links parent and child and moves currentId`; `path returns root to id`; `editUser adds a sibling user turn`; `regenerate adds an empty sibling assistant turn`; `siblings lists roots when parentId is null`; `switchTo follows the last child down to a leaf`; `functions do not mutate their input` (deep-frozen input).

`request.test.ts`: `system becomes a text block with cache_control`; `second-to-last message carries cache_control`; `buildRequest drops empty assistant turns and joins user turns` (path user "a", assistant "", user "b" → one user message with text `"a\n\nb"`); `uses chat model and maxTokens and stream true`; no `system` field when `system` is empty.

`turn.test.ts`: `applyEvent appends text_delta`; `applyEvent records usage from message_start and message_delta and stop_reason`; `applyEvent caps events at 500`; `runTurn stores metrics and outcome on completion` (fake `sendFn`).

`store.test.ts` (in-memory `Storage`, `vi.useFakeTimers()`): `loads saved state`; `saves 300 ms after a change`; `sets storageError when setItem throws and keeps state in memory`; `store refuses an unknown version and never writes` (stored `{"version": 2}` → `storageError` set, after a change and 1 s no `setItem` call); `corrupt JSON sets storageError and never writes`; `patchMessage ignores a missing chat or message`.

- [ ] **Step 2: Run them to verify they fail**

Run: `pnpm --dir web/ui test`
Expected: FAIL (cannot resolve `./tree`, `./request`, `./turn`, `./store`)

- [ ] **Step 3: Implement the four modules**

`cache_control` value `{type: 'ephemeral'}`; message content as `[{type: 'text', text, cache_control?}]`.

- [ ] **Step 4: Run tests with coverage**

Run: `pnpm --dir web/ui cover`
Expected: PASS; `src/lib` lines ≥ 80 %

- [ ] **Step 5: Commit**

```bash
git add web/ui/src/lib
git commit -m "feat(web): add the conversation tree, request builder, turn runner and store" -m "Client Web UI — Task 4: immutable conversation tree with branches, context builder with cache breakpoints, event reducer and localStorage store that never overwrites unreadable data."
```

### Task 5: Chat components

**Files:**
- Create: `web/ui/src/lib/markdown.ts`, `web/ui/src/lib/keys.ts`, `web/ui/src/components/{Sidebar,Thread,Message,Composer,TargetPicker,Markdown}.svelte`, `web/ui/src/lib/theme.css` (seed tokens `--bg`, `--fg` per `prefers-color-scheme`, grey steps via `color-mix(in oklab, var(--fg) N%, var(--bg))` for N = 3, 6, 10, 20, 40, 60)
- Modify: `web/ui/src/App.svelte` (layout: sidebar | thread + composer; owns one `AbortController` per streaming chat; deleting a chat aborts its stream), `web/ui/src/app.css`
- Test: `markdown.test.ts`, `keys.test.ts`

**Interfaces:**
- Consumes: Task 4 store, tree, request, turn; `GET /api/targets`
- Produces:
  - `markdown.ts`: `type Block = {kind: 'text'; text: string} | {kind: 'code'; lang: string; text: string; open: boolean}`; `blocks(text: string): Block[]`
  - `keys.ts`: `shouldSend(e: {key: string; shiftKey: boolean; isComposing: boolean; keyCode: number}, text: string): boolean`

- [ ] **Step 1: Write the failing tests**

`markdown.test.ts`: `splits text and fenced code with lang`; `an unclosed fence is an open code block`; `text without fences is one block`; `tildes and backticks inside text stay text`.

`keys.test.ts`: `shouldSend respects IME, Shift and empty input` — Enter sends `"hi"`; Shift+Enter does not; `isComposing: true` does not; `keyCode: 229` does not; Enter with `"  \n "` does not; other keys do not.

- [ ] **Step 2: Run them to verify they fail**

Run: `pnpm --dir web/ui test`
Expected: FAIL (cannot resolve `./markdown`, `./keys`)

- [ ] **Step 3: Implement `markdown.ts`, `keys.ts` and the components**

Behaviour per spec §5.2; `storageError` shows as a banner above the thread (spec §7). Code blocks render with `<pre><code>` and a Copy button; no `{@html}` anywhere (grep checks in Step 4). Thread sticks to bottom when `scrollHeight − scrollTop − clientHeight ≤ 80`. Send flow in `App.svelte`: `add` user turn under `currentId`, `add` empty assistant turn, `runTurn` with `onUpdate` → `patchMessage(chatId, assistantId, f)`.

- [ ] **Step 4: Run tests, check, build, and look at it**

Run: `pnpm --dir web/ui test && pnpm --dir web/ui check && ! grep -rn '{@html' web/ui/src && pnpm --dir web/ui build`
Expected: PASS, 0 errors, no `{@html}`, build succeeds.
Then run `go run ./edge/cmd/backend --listen 127.0.0.1:8000` and the BFF with a target `local` → `http://127.0.0.1:8000` (no key) and open `http://127.0.0.1:8090` in the browser pane: send, stop, edit → `‹ 1/2 ›`, reload keeps history, light and dark.

- [ ] **Step 5: Commit**

```bash
git add web/ui
git commit -m "feat(web): add the chat components" -m "Client Web UI — Task 5: sidebar, thread with auto-scroll, messages with branch switching, IME-safe composer with stop, target picker and block markdown."
```

### Task 6: Inspector

**Files:**
- Create: `web/ui/src/lib/inspect.ts`, `web/ui/src/components/Inspector.svelte`
- Modify: `web/ui/src/components/Message.svelte` (toggle per assistant turn)
- Test: `web/ui/src/lib/inspect.test.ts`

**Interfaces:**
- Consumes: `Meta`, `Metrics` (Tasks 3–4)
- Produces: `type Bar = {label: string; start: number; end: number; side: 'bff' | 'browser'}`; `waterfall(m: Metrics): Bar[]` (ms from `requestStart`); `tokensPerSecond(meta: Meta): number | null` (output tokens ÷ (end − firstToken) seconds; null without both)

- [ ] **Step 1: Write the failing tests**

`inspect.test.ts`: `waterfall stacks bff dns, connect, tls, ttfb in order then browser first byte, first token, total` (serverTiming `{dns: 1, connect: 2, tls: 3, ttfb: 100}`, firstByte 120, firstToken 130, end 500 → bars with those starts/ends); `waterfall omits phases that are missing (reused connection)`; `tokensPerSecond` for 100 tokens over 2 s → 50, and null when `firstToken` is missing.

- [ ] **Step 2: Run to verify it fails**

Run: `pnpm --dir web/ui test`
Expected: FAIL (cannot resolve `./inspect`)

- [ ] **Step 3: Implement `inspect.ts` and `Inspector.svelte`**

Sections per spec §1 criterion 2: route (target, `request-id`, `traceparent` sent, `x-l7`, `x-backend`), waterfall (bars as CSS widths on one axis), usage, status (outcome, HTTP status, error, `retry-after`), raw events (collapsed, `JSON` per line). The `traceparent` the BFF sent is exposed: the BFF also copies it into the response header `traceparent` (add to Task 1's copy list with a test `TestProxyEchoesTraceparent`, committed with this task).

- [ ] **Step 4: Run tests, coverage, build**

Run: `pnpm --dir web/ui cover && pnpm --dir web/ui check && pnpm --dir web/ui build && (cd web/bff && GOTOOLCHAIN=local go test -race -p 2 ./...)`
Expected: PASS, `src/lib` ≥ 80 %

- [ ] **Step 5: Commit**

```bash
git add web/ui web/bff
git commit -m "feat(web): add the request inspector" -m "Client Web UI — Task 6: per-answer inspector with route headers, a joined BFF and browser timing waterfall, usage, status and raw events."
```

### Task 7: Container and lab wiring

**Files:**
- Create: `web/Dockerfile` (stage `ui`: `node:24-alpine`, `corepack enable`, `pnpm install --frozen-lockfile`, `pnpm build`; stage `bff`: `golang:1.25-alpine`, copies `ui` output into `bff/dist`, `go build -p 2`; runtime `alpine:3.22` + `iproute2`, `jq`, entrypoint `web/entrypoint.sh`), `web/Dockerfile.dockerignore` (allow only `web/`, exclude `web/ui/node_modules`), `web/entrypoint.sh` (adds the route when `ROUTE_VIA` is set, then `exec /bff --listen 0.0.0.0:8090 --targets /targets.json`), `web/targets.lab.json` (`direct` → `http://host.docker.internal:8080`, key env `PLATFORM_API_KEY`, model `smollm2-135m-instruct`; `edge` → `https://10.100.0.1`, CA `/certs/ca.pem`, model `fake-model`), `lab/scripts/check-web.sh`
- Modify: `lab/docker-compose.yml` (service `web`, profile `web`, `cap_add: [NET_ADMIN]`, `extra_hosts: ["host.docker.internal:host-gateway"]`, env `ROUTE_VIA=10.0.0.2` and `PLATFORM_API_KEY=${PLATFORM_API_KEY:-}`, volumes `./certs:/certs:ro` and `../web/targets.lab.json:/targets.json:ro`, networks `internet: {ipv4_address: 10.0.0.20}` and `web-pub`, ports `127.0.0.1:8090:8090`; network `web-pub` not internal)

**Interfaces:**
- Consumes: BFF flags (Task 1), `lab/scripts/lib.sh` helpers
- Produces: `lab/scripts/check-web.sh` exits 0 when a POST to `http://127.0.0.1:8090/api/messages?target=edge` (stream, max_tokens 5) returns 200 with `x-l7`, `x-backend`, `server-timing` and a body containing `message_stop`

- [ ] **Step 1: Write the check script and run it to see it fail**

Run: `lab/scripts/check-web.sh`
Expected: FAIL (connection refused on 8090)

- [ ] **Step 2: Implement Dockerfile, entrypoint, compose service; start it**

`direct` needs `PLATFORM_API_KEY`; when it is empty the lab file's `direct` target would fail validation, so `entrypoint.sh` drops targets whose key env is empty before starting (`jq`, added to the runtime image) and logs which.
Run: `docker compose -f lab/docker-compose.yml --profile web up -d --build web`

- [ ] **Step 3: Run the check**

Run: `lab/scripts/check-web.sh`
Expected: PASS, prints the `x-l7`, `x-backend` and `server-timing` values

- [ ] **Step 4: Commit**

```bash
git add web/Dockerfile web/Dockerfile.dockerignore web/entrypoint.sh web/targets.lab.json lab/docker-compose.yml lab/scripts/check-web.sh
git commit -m "feat(web): run the BFF in the Edge lab" -m "Client Web UI — Task 7: container image, lab service on the internet network with a route to the VIP, and a check through the edge target."
```

### Task 8: Playwright flows and docs

**Files:**
- Create: `web/ui/playwright.config.ts` (Chromium only; `webServer`: `go run ./edge/cmd/backend --listen 127.0.0.1:18000 --token-delay 30ms` (cwd `edge`) and `go run . --listen 127.0.0.1:18090 --targets ../e2e-targets.json` (cwd `web/bff`); `baseURL http://127.0.0.1:18090`), `web/e2e-targets.json` (`local` → `http://127.0.0.1:18000`, model `fake-model`), `web/ui/e2e/chat.spec.ts`, `web/README.md`, `web/README.vi.md`
- Modify: `README.md`, `README.vi.md` (roadmap row: Client Web UI done, link `web/`), `docs/architecture-guide.html`, `docs/architecture-guide.vi.html` ("Built in web/" box at the start of chapter 7, like chapter 8's)

**Interfaces:**
- Consumes: everything above; the fake backend's `/_admin` (Task 2)

- [ ] **Step 1: Ask, then install Chromium**

Ask the user before downloading. Then: `pnpm --dir web/ui exec playwright install chromium`

- [ ] **Step 2: Write the specs**

`chat.spec.ts`: `send streams an answer` (text contains `word`); `stop keeps the partial answer` (max_tokens 200, Stop after the first word → label `stopped`, text non-empty); `edit creates a branch` (`‹ 2/2 ›` visible, clicking `‹` shows the first question); `reload keeps history`; `429 shows the error card` (POST `/_admin` `{"error_rate": 1, "error_status": 429}` → card shows `rate_limit_error` and a retry countdown; reset after); `inspector shows x-backend and ttfb`.

- [ ] **Step 3: Run them**

Run: `pnpm --dir web/ui build && pnpm --dir web/ui e2e`
Expected: 6 passed. A failure is a defect in Tasks 1–6: fix it there with a failing unit test first.

- [ ] **Step 4: Coverage and full suite**

Run: `(cd web/bff && GOTOOLCHAIN=local go test -race -cover -p 2 ./...) && pnpm --dir web/ui cover && (cd edge && GOTOOLCHAIN=local go test -race -p 2 ./backend/)`
Expected: PASS; BFF ≥ 80 %, `src/lib` ≥ 80 %. Record both numbers in the README.

- [ ] **Step 5: Write the docs**

README: what it is, the diagram from spec §3, how to run (host mode with the fake backend, with the Messages API, in the lab), the inspector fields, tests, results (coverage numbers, which flows Playwright covers), what was learned from Open WebUI and what was not copied.

- [ ] **Step 6: Commit**

```bash
git add web docs README.md README.vi.md
git commit -m "docs(web): add Playwright flows, the Client Web UI README and handbook status" -m "Client Web UI — Task 8: end-to-end flows against the fake backend, English and Vietnamese READMEs, roadmap row and handbook chapter 7 build status."
```
