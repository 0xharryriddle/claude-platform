<script lang="ts">
  import type { Chat } from '../lib/types';

  let {
    chats,
    selected,
    onSelect,
    onNew,
    onRename,
    onDelete,
  }: {
    chats: Chat[];
    selected: string | null;
    onSelect: (id: string) => void;
    onNew: () => void;
    onRename: (id: string, title: string) => void;
    onDelete: (id: string) => void;
  } = $props();

  let editing = $state<string | null>(null);
  let draft = $state('');

  function startRename(c: Chat) {
    editing = c.id;
    draft = c.title;
  }
  function commit() {
    if (editing && draft.trim()) onRename(editing, draft.trim());
    editing = null;
  }
</script>

<aside class="flex h-full w-64 shrink-0 flex-col border-r border-g10 bg-g3">
  <div class="p-3">
    <button class="w-full rounded-lg border border-g20 px-3 py-2 text-sm hover:bg-g6" onclick={onNew}>New chat</button>
  </div>
  <nav class="flex-1 overflow-y-auto px-2 pb-3" aria-label="Conversations">
    {#each chats as c (c.id)}
      <div class="group flex items-center gap-1 rounded-lg px-2 py-1.5 text-sm {c.id === selected ? 'bg-g10' : 'hover:bg-g6'}">
        {#if editing === c.id}
          <!-- svelte-ignore a11y_autofocus -->
          <input
            class="min-w-0 flex-1 rounded border border-g20 bg-bg px-1"
            bind:value={draft}
            autofocus
            onkeydown={(e) => (e.key === 'Enter' ? commit() : e.key === 'Escape' && (editing = null))}
            onblur={commit}
          />
        {:else}
          <button class="min-w-0 flex-1 truncate text-left" onclick={() => onSelect(c.id)} ondblclick={() => startRename(c)}>{c.title}</button>
          <button class="hidden text-xs text-g60 group-hover:block hover:text-fg" title="Rename" onclick={() => startRename(c)}>✎</button>
          <button
            class="hidden text-xs text-g60 group-hover:block hover:text-danger"
            title="Delete"
            onclick={() => confirm(`Delete "${c.title}"?`) && onDelete(c.id)}>✕</button
          >
        {/if}
      </div>
    {/each}
  </nav>
</aside>
