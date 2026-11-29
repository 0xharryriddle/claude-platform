import { describe, expect, it } from 'vitest';
import { createParser } from './sse';
import type { StreamEvent } from './types';

const enc = new TextEncoder();

function parse(chunks: (string | Uint8Array)[]): StreamEvent[] {
  const out: StreamEvent[] = [];
  const p = createParser((e) => out.push(e));
  for (const c of chunks) p.feed(typeof c === 'string' ? enc.encode(c) : c);
  p.end();
  return out;
}

describe('createParser', () => {
  it('parses events split across chunks inside a line', () => {
    expect(parse(['event: a\nda', 'ta: 1\n\n'])).toEqual([{ type: 'a', data: '1' }]);
  });

  it('keeps a UTF-8 character split across chunks', () => {
    const bytes = enc.encode('data: ệ\n\n');
    const cut = bytes.indexOf(0xe1) + 1; // inside the 3-byte sequence of ệ
    const out = parse([bytes.slice(0, cut), bytes.slice(cut)]);
    expect(out).toEqual([{ type: 'message', data: 'ệ' }]);
    expect(out[0].data).not.toContain('�');
  });

  it('handles CRLF, multi-line data and comments', () => {
    expect(parse([': ping\r\nevent: x\r\ndata: a\r\ndata: b\r\n\r\n'])).toEqual([{ type: 'x', data: 'a\nb' }]);
  });

  it('event without a type defaults to message', () => {
    expect(parse(['data: {}\n\n'])).toEqual([{ type: 'message', data: '{}' }]);
  });

  it('accepts a field without a space and ignores blocks without data', () => {
    expect(parse(['event:x\ndata:1\n\nevent: y\n\n'])).toEqual([{ type: 'x', data: '1' }]);
  });

  it('end flushes a final event without a trailing blank line', () => {
    expect(parse(['event: z\ndata: 2'])).toEqual([{ type: 'z', data: '2' }]);
  });
});
