import { afterEach, describe, expect, it, vi } from 'vitest';
import { parseServerTiming, send } from './stream';
import type { StreamEvent } from './types';

const enc = new TextEncoder();

function sse(events: [string, object][]): string {
  return events.map(([e, d]) => `event: ${e}\ndata: ${JSON.stringify({ type: e, ...d })}\n\n`).join('');
}

function stubFetch(status: number, body: string | string[], headers: Record<string, string> = {}) {
  const chunks = Array.isArray(body) ? body : [body];
  const fn = vi.fn(async (_url: string, init: RequestInit) => {
    const stream = new ReadableStream<Uint8Array>({
      start(c) {
        for (const ch of chunks) c.enqueue(enc.encode(ch));
        c.close();
      },
    });
    init.signal?.throwIfAborted();
    return new Response(stream, { status, headers });
  });
  vi.stubGlobal('fetch', fn);
  return fn;
}

function clock() {
  let t = 0;
  return () => (t += 10);
}

async function drain(r: { events: AsyncIterable<StreamEvent> }) {
  const out: StreamEvent[] = [];
  for await (const e of r.events) out.push(e);
  return out;
}

afterEach(() => vi.unstubAllGlobals());

const full = sse([
  ['message_start', { message: { usage: { input_tokens: 3 } } }],
  ['content_block_delta', { index: 0, delta: { type: 'text_delta', text: 'hi' } }],
  ['message_delta', { delta: { stop_reason: 'end_turn' }, usage: { output_tokens: 1 } }],
  ['message_stop', {}],
]);

describe('send', () => {
  it('send yields events and fills metrics', async () => {
    const f = stubFetch(200, full, { 'x-backend': 'backend-1', 'server-timing': 'ttfb;dur=12.5', 'content-type': 'text/event-stream' });
    const r = send('edge', { model: 'm' }, new AbortController().signal, clock());
    const events = await drain(r);
    expect(f.mock.calls[0][0]).toBe('/api/messages?target=edge');
    expect(events.map((e) => e.type)).toEqual(['message_start', 'content_block_delta', 'message_delta', 'message_stop']);
    expect(events[1].data.delta.text).toBe('hi');
    const m = r.metrics;
    expect(m.status).toBe(200);
    expect(m.headers['x-backend']).toBe('backend-1');
    expect(m.serverTiming.ttfb).toBe(12.5);
    expect(m.requestStart).toBeLessThan(m.firstByte!);
    expect(m.firstByte!).toBeLessThanOrEqual(m.firstToken!);
    expect(m.firstToken!).toBeLessThanOrEqual(m.end!);
    expect(m.outcome).toBe('ok');
  });

  it('send marks broken when message_stop never arrives', async () => {
    stubFetch(200, sse([['message_start', {}]]));
    const r = send('t', {}, new AbortController().signal);
    await drain(r);
    expect(r.metrics.outcome).toBe('broken');
  });

  it('send reports stream_error on event error', async () => {
    stubFetch(200, sse([['message_start', {}], ['error', { error: { type: 'overloaded_error', message: 'busy' } }]]));
    const r = send('t', {}, new AbortController().signal);
    await drain(r);
    expect(r.metrics.outcome).toBe('stream_error');
    expect(r.metrics.error).toEqual({ type: 'overloaded_error', message: 'busy' });
  });

  it('send reports http_error with the JSON error', async () => {
    stubFetch(429, '{"type":"error","error":{"type":"rate_limit_error","message":"slow"}}', { 'retry-after': '3' });
    const r = send('t', {}, new AbortController().signal);
    expect(await drain(r)).toEqual([]);
    expect(r.metrics.outcome).toBe('http_error');
    expect(r.metrics.status).toBe(429);
    expect(r.metrics.headers['retry-after']).toBe('3');
    expect(r.metrics.error).toEqual({ type: 'rate_limit_error', message: 'slow' });
  });

  it('send reports http_error for a non-JSON body', async () => {
    stubFetch(502, '<html>bad gateway</html>');
    const r = send('t', {}, new AbortController().signal);
    await drain(r);
    expect(r.metrics.outcome).toBe('http_error');
    expect(r.metrics.error).toEqual({ type: 'http_error', message: 'HTTP 502' });
  });

  it('send reports stopped when aborted', async () => {
    stubFetch(200, full);
    const ac = new AbortController();
    ac.abort();
    const r = send('t', {}, ac.signal);
    await drain(r);
    expect(r.metrics.outcome).toBe('stopped');
  });

  it('send reports stopped when aborted mid-stream', async () => {
    const ac = new AbortController();
    vi.stubGlobal('fetch', async () => {
      const stream = new ReadableStream<Uint8Array>({
        start(c) {
          c.enqueue(enc.encode(sse([['message_start', {}]])));
          ac.signal.addEventListener('abort', () => c.error(new DOMException('aborted', 'AbortError')));
        },
      });
      return new Response(stream, { status: 200 });
    });
    const r = send('t', {}, ac.signal);
    const seen: string[] = [];
    for await (const e of r.events) {
      seen.push(e.type);
      ac.abort();
    }
    expect(seen).toEqual(['message_start']);
    expect(r.metrics.outcome).toBe('stopped');
  });

  it('network_error when fetch rejects', async () => {
    vi.stubGlobal('fetch', async () => {
      throw new TypeError('Failed to fetch');
    });
    const r = send('t', {}, new AbortController().signal);
    await drain(r);
    expect(r.metrics.outcome).toBe('network_error');
    expect(r.metrics.error?.message).toContain('Failed to fetch');
  });

  it('parseServerTiming', () => {
    expect(parseServerTiming('dns;dur=0.4, ttfb;dur=212.0')).toEqual({ dns: 0.4, ttfb: 212 });
    expect(parseServerTiming('')).toEqual({});
    expect(parseServerTiming('cache, x;desc="a";dur=1')).toEqual({ x: 1 });
  });
});
