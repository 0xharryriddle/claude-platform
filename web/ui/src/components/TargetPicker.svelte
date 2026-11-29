<script lang="ts">
  import type { Chat } from '../lib/types';

  export type Target = { name: string; models: string[] };
  let { chat, targets, onChange }: { chat: Chat; targets: Target[]; onChange: (p: Partial<Chat>) => void } = $props();

  const models = $derived(targets.find((t) => t.name === chat.target)?.models ?? []);

  function pickTarget(name: string) {
    onChange({ target: name, model: targets.find((t) => t.name === name)?.models[0] ?? '' });
  }
</script>

<div class="flex flex-wrap items-center gap-2 border-b border-g10 px-4 py-2 text-sm">
  <label class="flex items-center gap-1 text-g60"
    >Target
    <select class="rounded border border-g20 bg-bg px-1 py-0.5 text-fg" value={chat.target} onchange={(e) => pickTarget(e.currentTarget.value)}>
      {#each targets as t}<option value={t.name}>{t.name}</option>{/each}
    </select>
  </label>
  <label class="flex items-center gap-1 text-g60"
    >Model
    <select class="rounded border border-g20 bg-bg px-1 py-0.5 text-fg" value={chat.model} onchange={(e) => onChange({ model: e.currentTarget.value })}>
      {#each models as m}<option value={m}>{m}</option>{/each}
    </select>
  </label>
  <label class="flex items-center gap-1 text-g60"
    >Max tokens
    <input
      class="w-20 rounded border border-g20 bg-bg px-1 py-0.5 text-fg"
      type="number"
      min="1"
      value={chat.maxTokens}
      onchange={(e) => onChange({ maxTokens: Math.max(1, Number(e.currentTarget.value) || 1024) })}
    />
  </label>
  <details class="w-full">
    <summary class="cursor-pointer text-g60">System prompt{chat.system ? ' (set)' : ''}</summary>
    <textarea
      class="mt-1 w-full rounded border border-g20 bg-bg p-2"
      rows="2"
      value={chat.system}
      onchange={(e) => onChange({ system: e.currentTarget.value })}
    ></textarea>
  </details>
</div>
