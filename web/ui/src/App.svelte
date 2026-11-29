<script lang="ts">
  import { get } from 'svelte/store';
  import { onMount } from 'svelte';
  import Sidebar from './components/Sidebar.svelte';
  import Thread from './components/Thread.svelte';
  import Composer from './components/Composer.svelte';
  import TargetPicker, { type Target } from './components/TargetPicker.svelte';
  import { createStore } from './lib/store';
  import { add, editUser, regenerate, switchTo } from './lib/tree';
  import { buildRequest } from './lib/request';
  import { runTurn } from './lib/turn';
  import type { Chat, History } from './lib/types';

  const { state: chats, storageError, patchMessage, flush } = createStore(localStorage);
  let targets = $state<Target[]>([]);
  let targetsError = $state('');
  let selected = $state<string | null>(null);
  let streaming = $state<Record<string, boolean>>({});
  const controllers = new Map<string, AbortController>();

  const list = $derived(Object.values($chats.chats).sort((a, b) => b.updatedAt - a.updatedAt));
  const chat = $derived(selected ? $chats.chats[selected] : undefined);

  onMount(async () => {
    selected = list[0]?.id ?? null;
    try {
      const r = await fetch('/api/targets');
      if (!r.ok) throw new Error(`HTTP ${r.status}`);
      targets = await r.json();
    } catch (e) {
      targetsError = `cannot load targets from the BFF: ${(e as Error).message}`;
    }
  });

  const id = () => crypto.randomUUID();

  function setChat(chatId: string, f: (c: Chat) => Chat) {
    chats.update((s) => (s.chats[chatId] ? { ...s, chats: { ...s.chats, [chatId]: f(s.chats[chatId]) } } : s));
  }
  const setHistory = (chatId: string, f: (h: History) => History) =>
    setChat(chatId, (c) => ({ ...c, history: f(c.history), updatedAt: Date.now() }));

  function newChat(): string {
    const t = targets[0];
    const c: Chat = {
      id: id(),
      title: 'New chat',
      target: t?.name ?? '',
      model: t?.models[0] ?? '',
      system: '',
      maxTokens: 1024,
      updatedAt: Date.now(),
      history: { messages: {}, currentId: null },
    };
    chats.update((s) => ({ ...s, chats: { ...s.chats, [c.id]: c } }));
    selected = c.id;
    return c.id;
  }

  function deleteChat(chatId: string) {
    controllers.get(chatId)?.abort();
    chats.update((s) => {
      const { [chatId]: _, ...rest } = s.chats;
      return { ...s, chats: rest };
    });
    if (selected === chatId) selected = list.find((c) => c.id !== chatId)?.id ?? null;
  }

  // stream answers userId into a new empty assistant turn assistantId.
  async function stream(chatId: string, userId: string, assistantId: string) {
    const c = get(chats).chats[chatId];
    const ac = new AbortController();
    controllers.set(chatId, ac);
    streaming[chatId] = true;
    try {
      await runTurn({
        target: c.target,
        body: buildRequest(c, userId),
        signal: ac.signal,
        onUpdate: (f) => patchMessage(chatId, assistantId, f),
      });
    } finally {
      controllers.delete(chatId);
      streaming[chatId] = false;
    }
  }

  function send(text: string) {
    const chatId = selected ?? newChat();
    const c = get(chats).chats[chatId];
    const [u, a] = [id(), id()];
    const now = Date.now();
    if (Object.keys(c.history.messages).length === 0) setChat(chatId, (x) => ({ ...x, title: text.slice(0, 40) }));
    setHistory(chatId, (h) =>
      add(add(h, h.currentId, { id: u, role: 'user', text, createdAt: now }), u, { id: a, role: 'assistant', text: '', createdAt: now }),
    );
    stream(chatId, u, a);
  }

  function edit(chatId: string, userId: string, text: string) {
    const [u, a] = [id(), id()];
    const now = Date.now();
    setHistory(chatId, (h) => add(editUser(h, userId, text, u, now), u, { id: a, role: 'assistant', text: '', createdAt: now }));
    stream(chatId, u, a);
  }

  function regen(chatId: string, assistantId: string) {
    const userId = get(chats).chats[chatId].history.messages[assistantId]?.parentId;
    if (!userId) return;
    const a = id();
    setHistory(chatId, (h) => regenerate(h, assistantId, a, Date.now()));
    stream(chatId, userId, a);
  }
</script>

<svelte:window onpagehide={flush} />

<div class="flex h-full">
  <Sidebar
    chats={list}
    {selected}
    onSelect={(i) => (selected = i)}
    onNew={newChat}
    onRename={(i, title) => setChat(i, (c) => ({ ...c, title }))}
    onDelete={deleteChat}
  />
  <main class="flex min-w-0 flex-1 flex-col">
    {#if $storageError}<div class="bg-danger/15 px-4 py-2 text-sm text-danger" role="alert">{$storageError}</div>{/if}
    {#if targetsError}<div class="bg-danger/15 px-4 py-2 text-sm text-danger" role="alert">{targetsError}</div>{/if}
    {#if chat}
      <TargetPicker {chat} {targets} onChange={(p) => setChat(chat.id, (c) => ({ ...c, ...p }))} />
      <Thread
        {chat}
        streaming={!!streaming[chat.id]}
        onSwitch={(m) => setHistory(chat.id, (h) => switchTo(h, m))}
        onEdit={(m, t) => edit(chat.id, m, t)}
        onRegenerate={(m) => regen(chat.id, m)}
      />
    {:else}
      <div class="flex flex-1 items-center justify-center text-g40">No chat selected.</div>
    {/if}
    <Composer
      streaming={!!(chat && streaming[chat.id])}
      disabled={targets.length === 0}
      onSend={send}
      onStop={() => chat && controllers.get(chat.id)?.abort()}
    />
  </main>
</div>
