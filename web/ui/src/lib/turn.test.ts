import { describe, expect, it } from 'vitest';
import { applyEvent, runTurn } from './turn';
import type { Message, Metrics, StreamEvent } from './types';

const base: Message = { id: 'a1', role: 'assistant', text: '', parentId: 'u1', childrenIds: [], createdAt: 1 };
const delta = (text: string): StreamEvent => ({ type: 'content_block_delta', data: { delta: { type: 'text_delta', text } } });

describe('applyEvent', () => {
  it('applyEvent appends text_delta', () => {
    const m = [delta('Hel'), delta('lo')].reduce(applyEvent, base);
    expect(m.text).toBe('Hello');
    expect(m.meta?.events).toHaveLength(2);
    expect(base.text).toBe('');
  });

  it('applyEvent records usage from message_start and message_delta and stop_reason', () => {
    const m = [
      { type: 'message_start', data: { message: { usage: { input_tokens: 9, cache_read_input_tokens: 4, output_tokens: 0 } } } },
      { type: 'message_delta', data: { delta: { stop_reason: 'end_turn' }, usage: { output_tokens: 7 } } },
    ].reduce(applyEvent, base);
    expect(m.meta?.usage).toEqual({ input_tokens: 9, cache_read_input_tokens: 4, output_tokens: 7 });
    expect(m.meta?.stopReason).toBe('end_turn');
  });

  it('applyEvent caps events at 500', () => {
    let m = base;
    for (let i = 0; i < 600; i++) m = applyEvent(m, delta('x'));
    expect(m.meta?.events).toHaveLength(500);
    expect(m.text).toHaveLength(600);
  });

  it('ignores deltas that are not text', () => {
    const m = applyEvent(base, { type: 'content_block_delta', data: { delta: { type: 'input_json_delta', partial_json: '{' } } });
    expect(m.text).toBe('');
  });
});

describe('runTurn', () => {
  it('runTurn stores metrics and outcome on completion', async () => {
    const metrics: Metrics = { requestStart: 0, headers: { 'x-backend': 'b1' }, serverTiming: {} };
    const sendFn: any = (target: string, body: object) => {
      expect(target).toBe('edge');
      expect(body).toEqual({ model: 'm' });
      async function* events() {
        yield delta('hi');
        yield { type: 'message_stop', data: {} };
        metrics.outcome = 'ok';
        metrics.end = 5;
      }
      return { events: events(), metrics };
    };
    let m = base;
    await runTurn({ target: 'edge', body: { model: 'm' }, signal: new AbortController().signal, onUpdate: (f) => (m = f(m)), sendFn });
    expect(m.text).toBe('hi');
    expect(m.meta?.target).toBe('edge');
    expect(m.meta?.metrics).toMatchObject({ outcome: 'ok', end: 5, headers: { 'x-backend': 'b1' } });
    expect(m.meta?.metrics).not.toBe(metrics); // a snapshot, not the live object
  });
});
