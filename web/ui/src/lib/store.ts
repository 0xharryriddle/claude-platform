import { writable, type Writable } from 'svelte/store';
import { patch } from './tree';
import type { Message, State } from './types';

const KEY = 'cp.chats';
const SAVE_DELAY_MS = 300;

// createStore keeps all chats in one localStorage entry. If the saved entry
// cannot be read (corrupt, unknown version) the app runs in memory and never
// writes, so the user's data is not overwritten by an empty state.
export function createStore(storage: Storage, now: () => number = Date.now) {
  const storageError: Writable<string | null> = writable(null);
  let readOnly = false;
  let initial: State = { version: 1, chats: {} };

  const raw = storage.getItem(KEY);
  if (raw !== null) {
    try {
      const parsed = JSON.parse(raw);
      if (parsed?.version !== 1 || typeof parsed.chats !== 'object' || parsed.chats === null) {
        readOnly = true;
        storageError.set(`saved chats have an unknown version (${parsed?.version}); not saving, to keep them intact`);
      } else initial = parsed;
    } catch (e) {
      readOnly = true;
      storageError.set(`saved chats are unreadable (${(e as Error).message}); not saving, to keep them intact`);
    }
  }

  const state = writable<State>(initial);
  let timer: ReturnType<typeof setTimeout> | undefined;
  let first = true;
  state.subscribe((s) => {
    if (first) return void (first = false);
    if (readOnly) return;
    clearTimeout(timer);
    timer = setTimeout(() => {
      try {
        storage.setItem(KEY, JSON.stringify(s));
        storageError.set(null);
      } catch (e) {
        storageError.set(`could not save chats: ${(e as Error).message}; they live in this tab only`);
      }
    }, SAVE_DELAY_MS);
  });

  function patchMessage(chatId: string, msgId: string, f: (m: Message) => Message) {
    state.update((s) => {
      const chat = s.chats[chatId];
      if (!chat || !chat.history.messages[msgId]) return s;
      return { ...s, chats: { ...s.chats, [chatId]: { ...chat, updatedAt: now(), history: patch(chat.history, msgId, f) } } };
    });
  }

  return { state, storageError, patchMessage };
}
