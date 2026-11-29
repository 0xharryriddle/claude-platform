import { describe, expect, it } from 'vitest';
import { tokensPerSecond, waterfall } from './inspect';
import type { Meta, Metrics } from './types';

const m = (over: Partial<Metrics>): Metrics => ({ requestStart: 1000, headers: {}, serverTiming: {}, ...over });

describe('waterfall', () => {
  it('waterfall stacks bff dns, connect, tls, ttfb in order then browser first byte, first token, total', () => {
    const bars = waterfall(m({ serverTiming: { dns: 1, connect: 2, tls: 3, ttfb: 100 }, firstByte: 1120, firstToken: 1130, end: 1500 }));
    expect(bars).toEqual([
      { label: 'dns', start: 0, end: 1, side: 'bff' },
      { label: 'connect', start: 1, end: 3, side: 'bff' },
      { label: 'tls', start: 3, end: 6, side: 'bff' },
      { label: 'ttfb', start: 6, end: 106, side: 'bff' },
      { label: 'first byte', start: 0, end: 120, side: 'browser' },
      { label: 'first token', start: 120, end: 130, side: 'browser' },
      { label: 'total', start: 0, end: 500, side: 'browser' },
    ]);
  });

  it('waterfall omits phases that are missing (reused connection)', () => {
    expect(waterfall(m({ serverTiming: { ttfb: 50 }, firstByte: 1060, end: 1070 }))).toEqual([
      { label: 'ttfb', start: 0, end: 50, side: 'bff' },
      { label: 'first byte', start: 0, end: 60, side: 'browser' },
      { label: 'total', start: 0, end: 70, side: 'browser' },
    ]);
    expect(waterfall(m({}))).toEqual([]);
  });
});

describe('tokensPerSecond', () => {
  const meta = (metrics: Metrics, output?: number): Meta => ({ metrics, usage: { output_tokens: output }, events: [], target: 't' });

  it('divides output tokens by the time after the first token', () => {
    expect(tokensPerSecond(meta(m({ firstToken: 1000, end: 3000 }), 100))).toBe(50);
  });

  it('is null without a first token, an end or output tokens', () => {
    expect(tokensPerSecond(meta(m({ end: 3000 }), 100))).toBeNull();
    expect(tokensPerSecond(meta(m({ firstToken: 1000 }), 100))).toBeNull();
    expect(tokensPerSecond(meta(m({ firstToken: 1000, end: 3000 })))).toBeNull();
    expect(tokensPerSecond(meta(m({ firstToken: 1000, end: 1000 }), 5))).toBeNull();
  });
});
