import { describe, expect, it } from 'vitest';
import { buildRequest } from './request';
import { add } from './tree';
import type { Chat, History } from './types';

function chat(turns: [string, 'user' | 'assistant', string][], system = ''): Chat {
  let h: History = { messages: {}, currentId: null };
  let parent: string | null = null;
  for (const [id, role, text] of turns) {
    h = add(h, parent, { id, role, text, createdAt: 1 });
    parent = id;
  }
  return { id: 'c', title: '', target: 't', model: 'm1', system, maxTokens: 64, updatedAt: 0, history: h };
}

const eph = { type: 'ephemeral' };

describe('buildRequest', () => {
  it('system becomes a text block with cache_control', () => {
    const r: any = buildRequest(chat([['u1', 'user', 'hi']], 'Be brief.'), 'u1');
    expect(r.system).toEqual([{ type: 'text', text: 'Be brief.', cache_control: eph }]);
  });

  it('no system field when system is empty', () => {
    expect('system' in (buildRequest(chat([['u1', 'user', 'hi']]), 'u1') as any)).toBe(false);
  });

  it('second-to-last message carries cache_control', () => {
    const r: any = buildRequest(chat([['u1', 'user', 'a'], ['a1', 'assistant', 'b'], ['u2', 'user', 'c']]), 'u2');
    expect(r.messages).toEqual([
      { role: 'user', content: [{ type: 'text', text: 'a' }] },
      { role: 'assistant', content: [{ type: 'text', text: 'b', cache_control: eph }] },
      { role: 'user', content: [{ type: 'text', text: 'c' }] },
    ]);
  });

  it('a single message has no breakpoint', () => {
    const r: any = buildRequest(chat([['u1', 'user', 'a']]), 'u1');
    expect(r.messages).toEqual([{ role: 'user', content: [{ type: 'text', text: 'a' }] }]);
  });

  it('buildRequest drops empty assistant turns and joins user turns', () => {
    const r: any = buildRequest(chat([['u1', 'user', 'a'], ['a1', 'assistant', '  '], ['u2', 'user', 'b']]), 'u2');
    expect(r.messages).toEqual([{ role: 'user', content: [{ type: 'text', text: 'a\n\nb' }] }]);
  });

  it('uses chat model and maxTokens and stream true', () => {
    const r: any = buildRequest(chat([['u1', 'user', 'a']]), 'u1');
    expect(r).toMatchObject({ model: 'm1', max_tokens: 64, stream: true });
    const c = chat([['u1', 'user', 'a']]);
    expect((buildRequest({ ...c, maxTokens: 0 }, 'u1') as any).max_tokens).toBe(1024);
  });
});
