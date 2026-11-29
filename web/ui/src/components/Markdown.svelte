<script lang="ts">
  import { blocks } from '../lib/markdown';

  let { text }: { text: string } = $props();
  let copied = $state(-1);

  async function copy(i: number, t: string) {
    await navigator.clipboard?.writeText(t);
    copied = i;
    setTimeout(() => (copied = -1), 1200);
  }
</script>

{#each blocks(text) as b, i}
  {#if b.kind === 'text'}
    <p class="whitespace-pre-wrap leading-relaxed [&+p]:mt-3">{b.text}</p>
  {:else}
    <div class="my-3 overflow-hidden rounded-lg border border-g10 bg-g3">
      <div class="flex items-center justify-between border-b border-g10 px-3 py-1 text-xs text-g60">
        <span>{b.lang || 'code'}{b.open ? ' …' : ''}</span>
        <button class="hover:text-fg" onclick={() => copy(i, b.text)}>{copied === i ? 'Copied' : 'Copy'}</button>
      </div>
      <pre class="overflow-x-auto p-3 text-sm"><code>{b.text}</code></pre>
    </div>
  {/if}
{/each}
