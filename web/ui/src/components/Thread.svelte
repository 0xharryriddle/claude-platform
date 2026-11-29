<script lang="ts">
  import { tick } from 'svelte';
  import MessageView from './Message.svelte';
  import { path, siblings } from '../lib/tree';
  import type { Chat } from '../lib/types';

  const STICK_PX = 80;

  let {
    chat,
    streaming,
    onSwitch,
    onEdit,
    onRegenerate,
  }: {
    chat: Chat;
    streaming: boolean;
    onSwitch: (id: string) => void;
    onEdit: (id: string, text: string) => void;
    onRegenerate: (id: string) => void;
  } = $props();

  let box: HTMLDivElement;
  let stick = $state(true);
  const thread = $derived(chat.history.currentId ? path(chat.history, chat.history.currentId) : []);
  const last = $derived(thread[thread.length - 1]);

  // Follow the stream unless the user scrolled up to read.
  $effect(() => {
    void last?.text;
    void thread.length;
    if (stick) tick().then(() => box && (box.scrollTop = box.scrollHeight));
  });

  function onScroll() {
    stick = box.scrollHeight - box.scrollTop - box.clientHeight <= STICK_PX;
  }
</script>

<div class="relative min-h-0 flex-1">
  <div bind:this={box} onscroll={onScroll} class="h-full overflow-y-auto">
    <div class="mx-auto max-w-3xl px-4 py-4">
      {#if thread.length === 0}
        <p class="mt-24 text-center text-g40">Send a message to start.</p>
      {/if}
      {#each thread as m (m.id)}
        <MessageView
          msg={m}
          siblings={siblings(chat.history, m.id)}
          {streaming}
          {onSwitch}
          onEdit={(t) => onEdit(m.id, t)}
          onRegenerate={() => onRegenerate(m.id)}
        />
      {/each}
    </div>
  </div>
  {#if !stick}
    <button
      class="absolute bottom-3 left-1/2 -translate-x-1/2 rounded-full border border-g20 bg-bg px-3 py-1 text-xs shadow"
      onclick={() => {
        stick = true;
        box.scrollTop = box.scrollHeight;
      }}>↓ Jump to bottom</button
    >
  {/if}
</div>
