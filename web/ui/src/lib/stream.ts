import { createParser } from './sse';
import type { Metrics, StreamEvent } from './types';

export function parseServerTiming(h: string): Record<string, number> {
  const out: Record<string, number> = {};
  for (const entry of h.split(',')) {
    const [name, ...params] = entry.trim().split(';');
    const dur = params.map((p) => p.trim()).find((p) => p.startsWith('dur='));
    if (name && dur) out[name] = Number(dur.slice(4));
  }
  return out;
}

const errorOf = (v: any): { type: string; message: string } | undefined =>
  v && typeof v.type === 'string' ? { type: v.type, message: String(v.message ?? '') } : undefined;

// send posts one Messages request through the BFF and streams its events. The
// returned metrics object is filled in as the stream progresses and is final
// once the iteration ends.
export function send(target: string, body: unknown, signal: AbortSignal, now: () => number = () => performance.now()) {
  const metrics: Metrics = { requestStart: now(), headers: {}, serverTiming: {} };

  async function* events(): AsyncGenerator<StreamEvent> {
    let sawStop = false;
    try {
      let resp: Response;
      try {
        resp = await fetch('/api/messages?target=' + encodeURIComponent(target), {
          method: 'POST',
          headers: { 'content-type': 'application/json' },
          body: JSON.stringify(body),
          signal,
        });
      } catch (err) {
        if (signal.aborted) metrics.outcome = 'stopped';
        else {
          metrics.outcome = 'network_error';
          metrics.error = { type: 'network_error', message: String((err as Error)?.message ?? err) };
        }
        return;
      }
      metrics.status = resp.status;
      resp.headers.forEach((v, k) => (metrics.headers[k] = v));
      metrics.serverTiming = parseServerTiming(resp.headers.get('server-timing') ?? '');

      if (!resp.ok) {
        const text = await resp.text().catch(() => '');
        metrics.firstByte = now();
        let err;
        try {
          err = errorOf(JSON.parse(text)?.error);
        } catch {}
        metrics.outcome = 'http_error';
        metrics.error = err ?? { type: 'http_error', message: `HTTP ${resp.status}` };
        return;
      }

      const queue: StreamEvent[] = [];
      const parser = createParser((e) => {
        let data: any = e.data;
        try {
          data = JSON.parse(e.data);
        } catch {}
        queue.push({ type: e.type, data });
      });
      const reader = resp.body!.getReader();
      try {
        for (;;) {
          const { done, value } = await reader.read();
          if (done) parser.end();
          else {
            metrics.firstByte ??= now();
            parser.feed(value);
          }
          for (const e of queue.splice(0)) {
            if (e.type === 'content_block_delta') metrics.firstToken ??= now();
            if (e.type === 'message_stop') sawStop = true;
            if (e.type === 'error' && !metrics.outcome) {
              metrics.outcome = 'stream_error';
              metrics.error = errorOf(e.data?.error) ?? { type: 'stream_error', message: String(e.data) };
            }
            yield e;
          }
          if (done) break;
        }
      } catch (err) {
        if (!signal.aborted && !metrics.outcome) metrics.error = { type: 'broken', message: String((err as Error)?.message ?? err) };
      } finally {
        reader.cancel().catch(() => {});
      }
    } finally {
      metrics.end = now();
      if (!metrics.outcome) metrics.outcome = signal.aborted ? 'stopped' : sawStop ? 'ok' : 'broken';
    }
  }

  return { events: events(), metrics };
}
