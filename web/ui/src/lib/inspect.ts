import type { Meta, Metrics } from './types';

export type Bar = { label: string; start: number; end: number; side: 'bff' | 'browser' };

// waterfall puts the BFF's upstream phases (from Server-Timing, sequential) and
// the browser's milestones on one axis, in ms from the browser's request start.
export function waterfall(m: Metrics): Bar[] {
  const bars: Bar[] = [];
  let t = 0;
  for (const label of ['dns', 'connect', 'tls', 'ttfb']) {
    const d = m.serverTiming[label];
    if (d === undefined) continue;
    bars.push({ label, start: t, end: t + d, side: 'bff' });
    t += d;
  }
  const at = (x?: number) => (x === undefined ? undefined : x - m.requestStart);
  const [fb, ft, end] = [at(m.firstByte), at(m.firstToken), at(m.end)];
  if (fb !== undefined) bars.push({ label: 'first byte', start: 0, end: fb, side: 'browser' });
  if (ft !== undefined) bars.push({ label: 'first token', start: fb ?? 0, end: ft, side: 'browser' });
  if (end !== undefined && bars.length) bars.push({ label: 'total', start: 0, end, side: 'browser' });
  return bars;
}

export function tokensPerSecond(meta: Meta): number | null {
  const { firstToken, end } = meta.metrics;
  const out = meta.usage?.output_tokens;
  if (firstToken === undefined || end === undefined || !out || end <= firstToken) return null;
  return out / ((end - firstToken) / 1000);
}
