import { describe, expect, it } from 'vitest';
import { add, editUser, patch, path, regenerate, siblings, switchTo } from './tree';
import type { History } from './types';

const empty: History = { messages: {}, currentId: null };
const u = (id: string, text = id) => ({ id, role: 'user' as const, text, createdAt: 1 });
const a = (id: string, text = id) => ({ id, role: 'assistant' as const, text, createdAt: 1 });

// u1 → a1 → u2 → a2
const chain = () => add(add(add(add(empty, null, u('u1')), 'u1', a('a1')), 'a1', u('u2')), 'u2', a('a2'));

function deepFreeze<T>(o: T): T {
  Object.values(o as object).forEach((v) => v && typeof v === 'object' && deepFreeze(v));
  return Object.freeze(o);
}

describe('tree', () => {
  it('add links parent and child and moves currentId', () => {
    const h = add(add(empty, null, u('u1')), 'u1', a('a1'));
    expect(h.messages.u1.childrenIds).toEqual(['a1']);
    expect(h.messages.a1.parentId).toBe('u1');
    expect(h.messages.u1.parentId).toBeNull();
    expect(h.currentId).toBe('a1');
  });

  it('path returns root to id', () => {
    expect(path(chain(), 'u2').map((m) => m.id)).toEqual(['u1', 'a1', 'u2']);
    expect(path(chain(), 'nope')).toEqual([]);
  });

  it('editUser adds a sibling user turn', () => {
    const h = editUser(chain(), 'u2', 'better', 'u2b', 5);
    expect(h.messages.a1.childrenIds).toEqual(['u2', 'u2b']);
    expect(h.messages.u2b).toMatchObject({ role: 'user', text: 'better', parentId: 'a1', createdAt: 5 });
    expect(h.currentId).toBe('u2b');
  });

  it('regenerate adds an empty sibling assistant turn', () => {
    const h = regenerate(chain(), 'a2', 'a2b', 6);
    expect(h.messages.u2.childrenIds).toEqual(['a2', 'a2b']);
    expect(h.messages.a2b).toMatchObject({ role: 'assistant', text: '', parentId: 'u2' });
    expect(h.currentId).toBe('a2b');
  });

  it('siblings lists roots when parentId is null', () => {
    const h = editUser(chain(), 'u1', 'other', 'u1b', 2);
    expect(siblings(h, 'u1')).toEqual(['u1', 'u1b']);
    expect(siblings(h, 'a2')).toEqual(['a2']);
    expect(siblings(h, 'nope')).toEqual([]);
  });

  it('switchTo follows the last child down to a leaf', () => {
    let h = editUser(chain(), 'u2', 'b', 'u2b', 2); // current: u2b
    h = add(h, 'u2b', a('a2b'));
    expect(switchTo(h, 'u2').currentId).toBe('a2');
    expect(switchTo(h, 'u1').currentId).toBe('a2b'); // last child of a1 is u2b
  });

  it('patch replaces one message and ignores a missing id', () => {
    const h = chain();
    const p = patch(h, 'a2', (m) => ({ ...m, text: 'x' }));
    expect(p.messages.a2.text).toBe('x');
    expect(patch(h, 'nope', (m) => m)).toBe(h);
  });

  it('functions do not mutate their input', () => {
    const h = deepFreeze(chain());
    expect(() => {
      add(h, 'a2', u('u3'));
      editUser(h, 'u2', 'b', 'u2b', 2);
      regenerate(h, 'a2', 'a2b', 2);
      switchTo(h, 'u1');
      patch(h, 'a2', (m) => ({ ...m, text: 'y' }));
    }).not.toThrow();
    expect(h.messages.a2.text).toBe('a2');
  });
});
