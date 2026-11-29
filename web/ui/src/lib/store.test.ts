import { beforeEach, afterEach, describe, expect, it, vi } from 'vitest';
import { get } from 'svelte/store';
import { createStore } from './store';
import type { Chat, State } from './types';

class MemStorage implements Storage {
  data = new Map<string, string>();
  setItem = vi.fn((k: string, v: string) => void this.data.set(k, v));
  get length() {
    return this.data.size;
  }
  clear() {
    this.data.clear();
  }
  getItem(k: string) {
    return this.data.get(k) ?? null;
  }
  key(i: number) {
    return [...this.data.keys()][i] ?? null;
  }
  removeItem(k: string) {
    this.data.delete(k);
  }
}

const chat = (id: string): Chat => ({
  id, title: 't', target: 'x', model: 'm', system: '', maxTokens: 1024, updatedAt: 0,
  history: { messages: { a: { id: 'a', role: 'assistant', text: '', parentId: null, childrenIds: [], createdAt: 0 } }, currentId: 'a' },
});

const addChat = (s: State, id: string): State => ({ ...s, chats: { ...s.chats, [id]: chat(id) } });

beforeEach(() => vi.useFakeTimers());
afterEach(() => vi.useRealTimers());

describe('createStore', () => {
  it('loads saved state', () => {
    const st = new MemStorage();
    st.data.set('cp.chats', JSON.stringify({ version: 1, chats: { c1: chat('c1') } }));
    const s = createStore(st);
    expect(Object.keys(get(s.state).chats)).toEqual(['c1']);
    expect(get(s.storageError)).toBeNull();
  });

  it('starts empty without saved state', () => {
    expect(get(createStore(new MemStorage()).state)).toEqual({ version: 1, chats: {} });
  });

  it('saves 300 ms after a change', () => {
    const st = new MemStorage();
    const s = createStore(st);
    s.state.update((v) => addChat(v, 'c1'));
    vi.advanceTimersByTime(299);
    expect(st.setItem).not.toHaveBeenCalled();
    vi.advanceTimersByTime(1);
    expect(st.setItem).toHaveBeenCalledTimes(1);
    expect(JSON.parse(st.data.get('cp.chats')!).chats.c1.id).toBe('c1');
  });

  it('sets storageError when setItem throws and keeps state in memory', () => {
    const st = new MemStorage();
    st.setItem.mockImplementation(() => {
      throw new DOMException('quota', 'QuotaExceededError');
    });
    const s = createStore(st);
    s.state.update((v) => addChat(v, 'c1'));
    vi.advanceTimersByTime(300);
    expect(get(s.storageError)).toMatch(/quota/i);
    expect(get(s.state).chats.c1).toBeDefined();
  });

  it('store refuses an unknown version and never writes', () => {
    const st = new MemStorage();
    st.data.set('cp.chats', '{"version": 2}');
    const s = createStore(st);
    expect(get(s.storageError)).toMatch(/version/);
    s.state.update((v) => addChat(v, 'c1'));
    vi.advanceTimersByTime(1000);
    expect(st.setItem).not.toHaveBeenCalled();
    expect(st.data.get('cp.chats')).toBe('{"version": 2}');
  });

  it('corrupt JSON sets storageError and never writes', () => {
    const st = new MemStorage();
    st.data.set('cp.chats', '{not json');
    const s = createStore(st);
    expect(get(s.storageError)).toMatch(/unreadable/);
    s.state.update((v) => addChat(v, 'c1'));
    vi.advanceTimersByTime(1000);
    expect(st.setItem).not.toHaveBeenCalled();
  });

  it('patchMessage ignores a missing chat or message', () => {
    const s = createStore(new MemStorage(), () => 42);
    s.state.update((v) => addChat(v, 'c1'));
    const before = get(s.state);
    s.patchMessage('gone', 'a', (m) => ({ ...m, text: 'x' }));
    s.patchMessage('c1', 'gone', (m) => ({ ...m, text: 'x' }));
    expect(get(s.state)).toBe(before);
    expect(get(s.state).chats.gone).toBeUndefined();
    s.patchMessage('c1', 'a', (m) => ({ ...m, text: 'x' }));
    expect(get(s.state).chats.c1.history.messages.a.text).toBe('x');
    expect(get(s.state).chats.c1.updatedAt).toBe(42);
  });

  it('saves during a steady stream of changes, at most every 300 ms', () => {
    const st = new MemStorage();
    const s = createStore(st);
    s.state.update((v) => addChat(v, 'c1'));
    for (let i = 0; i < 20; i++) {
      vi.advanceTimersByTime(50); // a token every 50 ms for 1 s
      s.patchMessage('c1', 'a', (m) => ({ ...m, text: m.text + 'x' }));
    }
    expect(st.setItem.mock.calls.length).toBeGreaterThanOrEqual(3);
    expect(st.setItem.mock.calls.length).toBeLessThanOrEqual(4);
    vi.advanceTimersByTime(300);
    expect(JSON.parse(st.data.get('cp.chats')!).chats.c1.history.messages.a.text).toHaveLength(20);
  });

  it('flush writes pending changes at once', () => {
    const st = new MemStorage();
    const s = createStore(st);
    s.state.update((v) => addChat(v, 'c1'));
    s.flush();
    expect(st.setItem).toHaveBeenCalledTimes(1);
    vi.advanceTimersByTime(1000);
    expect(st.setItem).toHaveBeenCalledTimes(1); // nothing left pending
  });

  it('flush never writes over unreadable data', () => {
    const st = new MemStorage();
    st.data.set('cp.chats', '{not json');
    const s = createStore(st);
    s.state.update((v) => addChat(v, 'c1'));
    s.flush();
    expect(st.setItem).not.toHaveBeenCalled();
  });
});
