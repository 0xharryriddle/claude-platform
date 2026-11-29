import type { History, Message } from './types';

// The conversation is a tree (handbook §7.1): editing a turn or regenerating an
// answer adds a sibling; the visible thread is the path from the root to
// currentId. Every function returns a new History and leaves its input alone.

type NewMessage = Pick<Message, 'id' | 'role' | 'text' | 'createdAt'>;

export function add(h: History, parentId: string | null, m: NewMessage): History {
  const messages: Record<string, Message> = { ...h.messages, [m.id]: { ...m, parentId, childrenIds: [] } };
  const parent = parentId ? h.messages[parentId] : undefined;
  if (parent) messages[parent.id] = { ...parent, childrenIds: [...parent.childrenIds, m.id] };
  return { messages, currentId: m.id };
}

export function path(h: History, id: string): Message[] {
  const out: Message[] = [];
  for (let m = h.messages[id]; m; m = m.parentId ? h.messages[m.parentId] : (undefined as any)) out.push(m);
  return out.reverse();
}

export function siblings(h: History, id: string): string[] {
  const m = h.messages[id];
  if (!m) return [];
  if (m.parentId) return h.messages[m.parentId]?.childrenIds ?? [id];
  return Object.values(h.messages)
    .filter((x) => x.parentId === null)
    .map((x) => x.id);
}

export function switchTo(h: History, id: string): History {
  let m = h.messages[id];
  if (!m) return h;
  while (m.childrenIds.length) m = h.messages[m.childrenIds[m.childrenIds.length - 1]];
  return { ...h, currentId: m.id };
}

export function editUser(h: History, id: string, text: string, newId: string, now: number): History {
  return add(h, h.messages[id]?.parentId ?? null, { id: newId, role: 'user', text, createdAt: now });
}

export function regenerate(h: History, assistantId: string, newId: string, now: number): History {
  return add(h, h.messages[assistantId]?.parentId ?? null, { id: newId, role: 'assistant', text: '', createdAt: now });
}

export function patch(h: History, id: string, f: (m: Message) => Message): History {
  const m = h.messages[id];
  if (!m) return h;
  return { ...h, messages: { ...h.messages, [id]: f(m) } };
}
