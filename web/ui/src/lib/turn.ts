import { send } from './stream';
import type { Message, Meta, StreamEvent } from './types';

const MAX_EVENTS = 500;

const emptyMeta = (): Meta => ({ metrics: { requestStart: 0, headers: {}, serverTiming: {} }, events: [], target: '' });

// applyEvent folds one SSE event into an assistant message.
export function applyEvent(m: Message, e: StreamEvent): Message {
  const meta = m.meta ?? emptyMeta();
  const next: Meta = { ...meta, events: meta.events.length < MAX_EVENTS ? [...meta.events, e] : meta.events };
  let text = m.text;
  const d = e.data;
  if (e.type === 'content_block_delta' && d?.delta?.type === 'text_delta') text += d.delta.text ?? '';
  if (e.type === 'message_start' && d?.message?.usage) next.usage = { ...next.usage, ...d.message.usage };
  if (e.type === 'message_delta') {
    if (d?.usage) next.usage = { ...next.usage, ...d.usage };
    if (d?.delta?.stop_reason) next.stopReason = d.delta.stop_reason;
  }
  return { ...m, text, meta: next };
}

// runTurn streams one request into a message through onUpdate, snapshotting
// the transport's metrics on every event and once more at the end.
export async function runTurn(o: {
  target: string;
  body: object;
  signal: AbortSignal;
  onUpdate: (f: (m: Message) => Message) => void;
  sendFn?: typeof send;
}): Promise<void> {
  const r = (o.sendFn ?? send)(o.target, o.body, o.signal);
  const withMetrics = (m: Message): Message => {
    const meta = m.meta ?? emptyMeta();
    return { ...m, meta: { ...meta, target: o.target, metrics: { ...r.metrics, headers: { ...r.metrics.headers } } } };
  };
  o.onUpdate(withMetrics);
  for await (const e of r.events) o.onUpdate((m) => withMetrics(applyEvent(m, e)));
  o.onUpdate(withMetrics);
}
