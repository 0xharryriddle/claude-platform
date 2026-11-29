<script lang="ts">
  import { onDestroy } from 'svelte';
  import Markdown from './Markdown.svelte';
  import Inspector from './Inspector.svelte';
  import type { Message } from '../lib/types';

  let {
    msg,
    siblings,
    streaming,
    onSwitch,
    onEdit,
    onRegenerate,
  }: {
    msg: Message;
    siblings: string[];
    streaming: boolean;
    onSwitch: (id: string) => void;
    onEdit: (text: string) => void;
    onRegenerate: () => void;
  } = $props();

  let editing = $state(false);
  let draft = $state('');
  let copied = $state(false);
  let inspecting = $state(false);
  let now = $state(Date.now());
  const tick = setInterval(() => (now = Date.now()), 1000);
  onDestroy(() => clearInterval(tick));

  const index = $derived(siblings.indexOf(msg.id));
  const metrics = $derived(msg.meta?.metrics);
  const outcome = $derived(metrics?.outcome);
  const failed = $derived(outcome === 'http_error' || outcome === 'stream_error' || outcome === 'network_error');
  // retry-after counts from when the error arrived: send time + request duration.
  const retryLeft = $derived.by(() => {
    const ra = Number(metrics?.headers['retry-after']);
    if (metrics?.status !== 429 || !ra || metrics.end === undefined) return 0;
    const deadline = msg.createdAt + (metrics.end - metrics.requestStart) + ra * 1000;
    return Math.max(0, Math.ceil((deadline - now) / 1000));
  });

  async function copy() {
    await navigator.clipboard?.writeText(msg.text);
    copied = true;
    setTimeout(() => (copied = false), 1200);
  }
</script>

<article class="group py-3" data-role={msg.role}>
  {#if msg.role === 'user'}
    {#if editing}
      <div class="ml-auto max-w-[85%]">
        <textarea class="w-full rounded-xl border border-g20 bg-bg p-3" rows="3" bind:value={draft}></textarea>
        <div class="mt-1 flex justify-end gap-2 text-sm">
          <button class="rounded px-2 py-1 hover:bg-g6" onclick={() => (editing = false)}>Cancel</button>
          <button
            class="rounded bg-accent px-2 py-1 text-bg"
            disabled={!draft.trim()}
            onclick={() => {
              editing = false;
              onEdit(draft.trim());
            }}>Send</button
          >
        </div>
      </div>
    {:else}
      <div class="ml-auto w-fit max-w-[85%] rounded-2xl bg-g6 px-4 py-2"><Markdown text={msg.text} /></div>
    {/if}
  {:else}
    <div class="max-w-full">
      {#if msg.text}<Markdown text={msg.text} />{:else if !metrics?.outcome}<span class="animate-pulse text-g40">●</span>{/if}
      {#if outcome === 'stopped'}<p class="mt-1 text-xs text-g60">stopped</p>{/if}
      {#if outcome === 'broken'}<p class="mt-1 text-xs text-danger">broken: the stream ended before message_stop</p>{/if}
      {#if failed && metrics?.error}
        <div class="mt-2 rounded-lg border border-danger/40 bg-danger/10 px-3 py-2 text-sm" role="alert">
          <p class="font-medium text-danger">{metrics.error.type}{metrics.status ? ` (HTTP ${metrics.status})` : ''}</p>
          <p class="text-g60">{metrics.error.message}</p>
          {#if retryLeft > 0}<p class="mt-1 text-xs">retry in {retryLeft}s</p>{/if}
          <button class="mt-1 rounded border border-g20 px-2 py-0.5 text-xs hover:bg-g6" disabled={streaming} onclick={onRegenerate}>Retry</button>
        </div>
      {/if}
    </div>
  {/if}

  {#if !editing}
    <div class="mt-1 flex items-center gap-2 text-xs text-g60 {msg.role === 'user' ? 'justify-end' : ''}">
      {#if siblings.length > 1}
        <span class="flex items-center gap-1" aria-label="Branches">
          <button disabled={index <= 0 || streaming} onclick={() => onSwitch(siblings[index - 1])} aria-label="Previous branch">‹</button>
          <span>{index + 1}/{siblings.length}</span>
          <button disabled={index >= siblings.length - 1 || streaming} onclick={() => onSwitch(siblings[index + 1])} aria-label="Next branch">›</button>
        </span>
      {/if}
      <span class="flex gap-2 opacity-0 transition-opacity group-hover:opacity-100 focus-within:opacity-100">
        {#if msg.role === 'user'}
          <button
            disabled={streaming}
            onclick={() => {
              draft = msg.text;
              editing = true;
            }}>Edit</button
          >
        {:else}
          <button disabled={streaming} onclick={onRegenerate}>Regenerate</button>
          {#if msg.meta}<button aria-expanded={inspecting} onclick={() => (inspecting = !inspecting)}>Inspect</button>{/if}
        {/if}
        <button onclick={copy}>{copied ? 'Copied' : 'Copy'}</button>
      </span>
    </div>
    {#if inspecting && msg.meta}<Inspector meta={msg.meta} />{/if}
  {/if}
</article>
